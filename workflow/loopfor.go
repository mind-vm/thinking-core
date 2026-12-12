package workflow

import (
	"sort"
	"time"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/pgstore"
	"github.com/mind-vm/thinking-core/workflow/scriptcheck"
)

const (
	// defaultMaxCalls and defaultMaxResultBytes are the engine's gate caps.
	// The core sets none, because a CLI doing repository work legitimately
	// makes hundreds of calls; an unattended agent has no one to notice one
	// that runs away.
	defaultMaxCalls       = 50
	defaultMaxResultBytes = 256 << 10
)

// phaseTimeout is the cap on one phase of this agent: its definition may
// lower the engine's, never raise it.
func (e *Engine) phaseTimeout(def Definition) time.Duration {
	t := e.opts.PhaseTimeout
	if s := time.Duration(def.Limits.PhaseTimeoutSeconds) * time.Second; s > 0 && s < t {
		t = s
	}
	return t
}

// loopFor builds the loop for one phase of one agent. It is built per phase,
// not per engine: every phase has its own buffered stores, and the model
// client, the policy and the capabilities depend on the agent and its tenant.
func (e *Engine) loopFor(ag Agent, def Definition, phase *pgstore.Phase) (agentloop.Loop, *effectStage) {
	client := e.llmFor(ag, def)

	// The core's defaults first, then the host's, so an application can
	// replace one by name. The packs that need an engine (waiting) are not
	// optional: an agent that cannot suspend would block a worker on sleep()
	// and on every approval.
	caps := map[string]agentloop.Capability{}
	for _, c := range agentloop.DefaultCapabilities(client, def.Model) {
		caps[c.Name] = c
	}
	for name, c := range e.opts.Capabilities {
		if c.Name == "" {
			c.Name = name
		}
		caps[name] = c
	}
	// Effects stage into this phase's buffer and are written by its commit.
	// Their cache records wait for the same commit: a record that outlived a
	// rolled-back phase would answer the re-run from the cache, and the
	// intent would be lost.
	stage := &effectStage{}
	for name, ef := range e.opts.Effects {
		caps[name] = effectCapability(name, ef, stage)
	}
	phase.DeferPuts(func(name string) bool { _, ok := e.opts.Effects[name]; return ok })
	caps["sleep"] = agentloop.Capability{
		Name: "sleep", Description: "sleep(ms), by suspending the run", AlwaysOn: true,
		Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) { return []sandbox.Pack{sandbox.SleepPack()}, nil },
	}
	caps["input"] = agentloop.Capability{
		Name: "input", Description: "ask(), by suspending the run", AlwaysOn: true,
		Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{sandbox.InputPack(sandbox.SuspendForInput())}, nil
		},
	}
	names := make([]string, 0, len(caps))
	for n := range caps {
		names = append(names, n)
	}
	sort.Strings(names) // a stable system prompt: the order of a map is not
	list := make([]agentloop.Capability, 0, len(caps))
	for _, n := range names {
		list = append(list, caps[n])
	}

	// The allowlist is the definition's alone and never nil, so a definition
	// that names no packs gets the always-on ones and nothing else.
	enabled := nonNil(def.Packs)
	grants := e.store.Grants()
	maxCalls, maxBytes := defaultMaxCalls, defaultMaxResultBytes
	if n := def.Limits.MaxCallsPerScript; n > 0 && n < maxCalls {
		maxCalls = n
	}
	if n := def.Limits.MaxResultBytes; n > 0 && n < maxBytes {
		maxBytes = n
	}
	specs := newSpecIndex()
	builder := &phaseBuilder{
		inner: &agentloop.DefaultSandboxBuilder{
			Capabilities:        list,
			EnabledCapabilities: &enabled,
		},
		gate: sandbox.GateConfig{
			// Nobody can be asked while a worker holds the script, so a
			// call that needs a person suspends it instead.
			Approvals:      sandbox.SuspendingApprovals(),
			MaxCalls:       maxCalls,
			MaxResultBytes: maxBytes,
		},
		store: grants,
		specs: specs,
	}

	return agentloop.New(agentloop.Config{
		LLM:            client,
		Sessions:       phase,
		Steps:          phase,
		SandboxBuilder: warnBuilder{SandboxBuilder: builder, e: e},
		Policy:         e.policyFor(ag, def, specs, phase),
		// Shared with the next phase through the database: a script that
		// waited is re-run by a different phase, often a different process.
		CallCache:      phase.Calls(),
		Model:          def.Model,
		MaxIterations:  def.Limits.MaxIterations,
		RunTimeout:     e.phaseTimeout(def),
		ScriptCheck:    scriptcheck.Check,
		Redactor:       e.opts.Redactor,
		TracerProvider: e.opts.TracerProvider,
	}), stage
}
