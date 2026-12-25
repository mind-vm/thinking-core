package workflow

import (
	"context"
	"io"
	"sort"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/llm"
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
	return phaseTimeoutFor(&e.opts, def)
}

func phaseTimeoutFor(o *Options, def Definition) time.Duration {
	t := o.PhaseTimeout
	if s := time.Duration(def.Limits.PhaseTimeoutSeconds) * time.Second; s > 0 && s < t {
		t = s
	}
	return t
}

// loopEnv is everything a loop needs from outside the definition: the model,
// the stores, the policy's two reads. The engine fills it from Postgres; a
// simulation fills it from memory, so both run the same loop, policy and
// taint check and differ only in where the state lives.
type loopEnv struct {
	client   llm.Client
	sessions agentloop.SessionStore
	steps    agentloop.StepStore
	calls    sandbox.CallCache
	// grants is wrapped in onceGrants by the builder, as for the engine.
	grants  sandbox.GrantStore
	history taintHistory
	// written is what this phase has buffered but not committed; nil when
	// nothing is buffered.
	written func() []agentloop.RunStep
	rules   func(context.Context) (tenantPolicy, error)
	stage   *effectStage
	// observer is passed to the gate; nil in production.
	observer sandbox.CallObserver
	// wrapBuilder wraps the sandbox builder (the engine's warning about
	// irreversible functions that are not Effects); nil is none.
	wrapBuilder func(agentloop.SandboxBuilder) agentloop.SandboxBuilder
	// now is the loop's clock; nil is time.Now.
	now func() time.Time
	// simulation makes the gate a simulated one (see sandbox.Simulation); nil
	// in production. It is passed to the builder's gate beside observer, so
	// the sandbox cuts its real handlers off at SetGate, not only in the
	// answer order.
	simulation *sandbox.Simulation
	// wrapPolicy wraps the agent's policy; nil is none. A simulation uses it
	// to see the arguments of calls the policy refuses or holds for approval,
	// which never reach the observer.
	wrapPolicy func(sandbox.Policy) sandbox.Policy
	// children counts the agents a workflow run has started; nil in a
	// simulation, which starts none.
	children func(ctx context.Context, parentID string, seq int64) (int, error)
	// childOpen refuses an agent version that may no longer be started; nil
	// in a simulation.
	childOpen func(ctx context.Context, name string, version int) error
	// keyHolder says which other live instance of the definition holds a
	// correlation key; nil in a simulation.
	keyHolder func(ctx context.Context, key string) (string, error)
	// entropy is where script seeds come from; nil is crypto/rand. One reader
	// per loop and never shared: the loop reads it without a lock.
	entropy io.Reader
	// ownAI is set by buildLoop when the sandbox was given the engine's own
	// ai pack, which is what tells a simulation that a function named "ai" is
	// the metered one. A host can bind any function to that name, so the name
	// alone never frees it. nil is not tracked (production).
	ownAI *atomic.Bool
	// scripts runs a workflow that is not JavaScript; nil is JavaScript. The
	// engine leaves it nil, as it stores no other workflow.
	scripts agentloop.Language
}

// loopFor builds the loop for one phase of one agent. It is built per phase,
// not per engine: every phase has its own buffered stores, and the model
// client, the policy and the capabilities depend on the agent and its tenant.
func (e *Engine) loopFor(ag Agent, def Definition, phase *pgstore.Phase) (agentloop.Loop, *effectStage) {
	// Effects stage into this phase's buffer and are written by its commit.
	// Their cache records wait for the same commit: a record that outlived a
	// rolled-back phase would answer the re-run from the cache, and the
	// intent would be lost.
	stage := &effectStage{}
	// A definition is stored by whichever process takes the request, which
	// need not know the packs this worker was built with (an admin CLI is
	// often the stock binary), so only a worker can tell that a pack is
	// missing. Building the sandbox skips the name, and the agent runs
	// without a tool its definition promised; say so once, loudly.
	if err := checkPacks(e.opts, def.Packs); err != nil {
		if _, seen := e.warned.LoadOrStore("pack\x00"+def.ID+"\x00"+strconv.Itoa(def.Version), true); !seen {
			e.log.Warn("workflow: this worker cannot provide a pack the definition names; the agent runs without it",
				"definition", def.ID, "version", def.Version, "error", err)
		}
	}
	// The workflow builtins stage into the same buffer, so their records wait
	// with it too.
	phase.DeferPuts(func(name string) bool { _, ok := e.opts.Effects[name]; return ok || wfStaged[name] })
	env := loopEnv{
		client:   e.llmFor(ag, def),
		sessions: phase,
		steps:    phase,
		// Shared with the next phase through the database: a script that
		// waited is re-run by a different phase, often a different process.
		calls:    phase.Calls(),
		grants:   e.store.Grants(),
		history:  e.store,
		written:  phase.Written,
		rules:    e.tenantRules(ag),
		stage:    stage,
		children: e.countChildren,
		childOpen: func(ctx context.Context, name string, version int) error {
			return e.agentVersionOpen(ctx, ag.TenantID, name, version)
		},
		keyHolder: func(ctx context.Context, key string) (string, error) {
			return e.otherKeyHolder(ctx, ag, key)
		},
		wrapBuilder: func(b agentloop.SandboxBuilder) agentloop.SandboxBuilder {
			return warnBuilder{SandboxBuilder: b, e: e}
		},
	}
	return buildLoop(&e.opts, ag, def, env), stage
}

// buildLoop assembles the loop from parts, with no Postgres in sight.
func buildLoop(o *Options, ag Agent, def Definition, env loopEnv) agentloop.Loop {
	client := env.client

	// The core's defaults first, then the host's, so an application can
	// replace one by name. The packs that need an engine (waiting) are not
	// optional: an agent that cannot suspend would block a worker on sleep()
	// and on every approval.
	// Declared first: a workflow's spawn reads it when the script runs, long
	// after the sandbox filled it.
	specs := newSpecIndex()
	caps := map[string]agentloop.Capability{}
	for _, c := range agentloop.DefaultCapabilities(client, def.Model) {
		caps[c.Name] = c
	}
	for name, c := range o.Capabilities {
		if c.Name == "" {
			c.Name = name
		}
		caps[name] = c
	}
	for name, ef := range o.Effects {
		caps[name] = effectCapability(name, ef, env.stage)
	}
	workflow := def.Kind == KindWorkflow
	if workflow {
		// A workflow does not judge; see workflowPolicy. Not building the
		// pack is the first line, the policy the second.
		delete(caps, "ai")
		maxChildren := defaultMaxChildren
		if n := def.Limits.MaxChildren; n > 0 && n < maxChildren {
			maxChildren = n
		}
		caps["workflow"] = workflowCapability(env.stage, wfEnv{agents: def.Agents, maxChildren: maxChildren, children: env.children, open: env.childOpen, sources: specs.taintSources, signals: def.Signals, key: ag.CorrelationKey, keyHolder: env.keyHolder, runVersion: int64(ag.RunVersion)})
	}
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
	// Only the engine's default ai capability is marked. A host capability
	// under "ai", or a host function named ai in another capability, leaves
	// the flag unset: the sandbox panics on a duplicate function name, so when
	// the flag is set the name belongs to the engine's pack and to nothing else.
	_, hostCap := o.Capabilities["ai"]
	_, hostEffect := o.Effects["ai"]
	if c, ok := caps["ai"]; ok && env.ownAI != nil && !hostCap && !hostEffect {
		inner := c.Build
		flag := env.ownAI
		c.Build = func(bc agentloop.BuildContext) ([]sandbox.Pack, error) {
			packs, err := inner(bc)
			if err == nil && len(packs) > 0 {
				flag.Store(true)
			}
			return packs, err
		}
		caps["ai"] = c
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
	grants := env.grants
	maxCalls, maxBytes := defaultMaxCalls, defaultMaxResultBytes
	if workflow {
		maxCalls = defaultWorkflowMaxCalls
	}
	if n := def.Limits.MaxCallsPerScript; n > 0 && n < maxCalls {
		maxCalls = n
	}
	if n := def.Limits.MaxResultBytes; n > 0 && n < maxBytes {
		maxBytes = n
	}
	builder := &phaseBuilder{
		inner: &agentloop.DefaultSandboxBuilder{
			Capabilities:        list,
			EnabledCapabilities: &enabled,
		},
		gate: sandbox.GateConfig{
			// Nobody can be asked while a worker holds the script, so a
			// call that needs a person suspends it instead.
			Approvals:      wfApprovals{inner: sandbox.SuspendingApprovals()},
			MaxCalls:       maxCalls,
			MaxResultBytes: maxBytes,
			Observer:       env.observer,
			Simulation:     env.simulation,
		},
		store: grants,
		specs: specs,
	}

	var sb agentloop.SandboxBuilder = builder
	if env.wrapBuilder != nil {
		sb = env.wrapBuilder(sb)
	}
	policy := agentPolicy(env.rules, ag, def, specs, env.history, env.written, o.Redactor)
	if workflow {
		// Only the Effects this definition enabled: those are the ones whose
		// function the engine built from the Effect. A name registered but not
		// enabled may be bound by a host capability to a direct call, and
		// exempting it by name would let that call through as if delivered
		// after the commit.
		own := map[string]Effect{}
		for _, n := range enabled {
			if ef, ok := o.Effects[n]; ok {
				own[n] = ef
			}
		}
		policy = workflowPolicy(policy, own, specs)
	}
	if env.wrapPolicy != nil {
		policy = env.wrapPolicy(policy)
	}
	check := scriptcheck.Check
	if env.scripts != nil {
		check = nil // it reads JavaScript; the language has checked its own
	}
	return agentloop.New(agentloop.Config{
		Language:       env.scripts,
		LLM:            client,
		Sessions:       env.sessions,
		Steps:          env.steps,
		SandboxBuilder: sb,
		Policy:         policy,
		CallCache:      env.calls,
		Model:          def.Model,
		MaxIterations:  def.Limits.MaxIterations,
		RunTimeout:     phaseTimeoutFor(o, def),
		ScriptCheck:    check,
		AnswerCheck:    answerCheck(def),
		Redactor:       o.Redactor,
		TracerProvider: o.TracerProvider,
		Now:            env.now,
		Entropy:        env.entropy,
		// Zero would mean one, and negative unlimited; with no check it is
		// never read, so the default config stays as it was.
		MaxAnswerCorrections: answerCorrectionsFor(def),
	})
}
