package workflow

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	mrand "math/rand/v2"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentloopmem"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

const (
	// simSession is every simulated run's session id. It is a constant so two
	// runs of one scenario produce the same effect keys and cache keys, and so
	// the report does not depend on a random id.
	simSession = "simulation"

	// maxSimSteps bounds the phases one run may take. The loop's own
	// MaxIterations bounds model calls; this bounds a driver that keeps
	// resuming (a script that sleeps and asks in a loop).
	maxSimSteps = 500

	defaultSimulationTimeout = 5 * time.Minute
)

// SimulationInput is one scenario run against one definition.
type SimulationInput struct {
	Scenario   *scenario.Scenario
	Definition Definition
	// Policy is the tenant's policy document (tenants.policy); empty is {}. A
	// scenario never carries one: what the tenant allows is the tenant's to
	// say, or the test would prove nothing about production.
	Policy json.RawMessage
	// Runs is how many times the scenario runs; 0 is 1. Every run is
	// independent and, with a scripted model, identical.
	Runs int
	// Agents are the definitions of the agents a workflow declares, pinned
	// as the workflow pins them, by the name the workflow calls them. A
	// scenario that runs a child (agents.<name>.llm) needs its definition
	// here; one that only stubs a child needs it for the output schema, and
	// without it a stub is delivered as the plain text it is.
	Agents map[string]Definition

	// Probe is what a model probe spends with: the real model and a cap. A
	// scenario with model: real is refused without it, and Options.LLM is never
	// a substitute: the authoring facade and the proposal check call Simulate
	// with the worker's options, and a client there would let an assistant's
	// scenario spend the tenant's money.
	Probe *Probe

	// probeRun is Probe once Simulate has put a meter in front of it, per run.
	probeRun *realModel

	// shadowRun is set only by the engine's shadow path, never by a caller of
	// Simulate: what a shadow run may read for real is a decision about a
	// tenant and its money, and a field a scenario file could reach would let
	// a file make it.
	shadowRun *shadowRun

	// replayRun is set only by the engine's replay path, for the same reason
	// as shadowRun: it is a claim about what production did.
	replayRun *replayRun
}

// ErrReplayScenario is the refusal of a scenario with a replay block by
// Simulate: a replay needs the record of an ended instance, which only the
// engine's replay path can read.
var ErrReplayScenario = errors.New("workflow: a replay answers from an ended instance's record; start it with POST /v1/replays or `workflow replay`")

// ErrShadowScenario is the refusal of a scenario with a shadow block by
// Simulate, which has no sources, no tenant and no budget to read for real
// with.
var ErrShadowScenario = errors.New("workflow: a shadow run reads production systems; start it with POST /v1/shadow-runs or `workflow shadow`")

// Simulate runs a scenario with nothing real behind it: no database, no
// worker, and the engine's own loop, policy, taint check and script check. The
// error is for input that cannot be run at all; everything that happens during
// a run, including a failure, is in the report.
//
// Options needs only what the loop reads (Capabilities, Effects, Redactor,
// PhaseTimeout, ApprovalTTL, SimulationTimeout); there is no Pool.
func Simulate(ctx context.Context, o Options, in SimulationInput) (*scenario.Report, error) {
	if in.Scenario == nil {
		return nil, errors.New("workflow: Simulate needs a scenario")
	}
	if err := in.Scenario.Validate(); err != nil {
		return nil, fmt.Errorf("workflow: scenario: %w", err)
	}
	if in.Scenario.Shadow != nil {
		return nil, ErrShadowScenario
	}
	if in.Scenario.Replay != nil {
		return nil, ErrReplayScenario
	}
	if err := checkProbeInput(in); err != nil {
		return nil, err
	}
	// A scenario that says workflow: and a definition that is an agent (or the
	// reverse) would run one thing and check the expectations of another.
	if wf := in.Definition.Kind == KindWorkflow; wf != in.Scenario.IsWorkflow() {
		return nil, fmt.Errorf("%w: scenario %q runs a %s, but definition %s is a %s", ErrInvalidDefinition,
			in.Scenario.Name, kindName(in.Scenario.IsWorkflow()), in.Definition.ID, kindName(wf))
	}
	if in.Definition.Kind == KindWorkflow {
		// What publishing checks, so a draft is refused here for the reason it
		// would be refused there, not run into confusing gaps.
		lang, err := languageOf(&o, in.Definition)
		if err == nil {
			err = checkWorkflowIn(lang, in.Definition)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: definition %s: %v", ErrInvalidDefinition, in.Definition.ID, err)
		}
		// A draft has not been published, so it has no recorded names: read
		// them from the code as publishing does, so a signal() the draft makes
		// is checked against the same list.
		if in.Definition.Signals == nil {
			names, err := lang.Signals(in.Definition.Code)
			if err != nil {
				return nil, fmt.Errorf("%w: definition %s: %v", ErrInvalidDefinition, in.Definition.ID, err)
			}
			in.Definition.Signals = names
		}
		for i, g := range in.Scenario.Signals {
			if !slices.Contains(in.Definition.Signals, g.Name) {
				return nil, fmt.Errorf("workflow: scenario: signals[%d].name: %q is not a signal this workflow waits for (it waits for: %s)", i, g.Name, strings.Join(in.Definition.Signals, ", "))
			}
		}
	}
	if _, err := newSimSignals(withSimDefaults(o), in.Scenario, in.Definition); err != nil {
		return nil, fmt.Errorf("workflow: scenario: %w", err)
	}
	if _, err := parseTenantPolicy(in.Policy); err != nil {
		return nil, err
	}
	if err := validateEffects(o.Effects, o.Capabilities); err != nil {
		return nil, err
	}
	if err := checkPacks(o, in.Definition.Packs); err != nil {
		return nil, err
	}
	if err := checkAuthoringPacks(in.Definition); err != nil {
		return nil, fmt.Errorf("%w: definition %s: %v", ErrInvalidDefinition, in.Definition.ID, err)
	}
	if err := checkSimAgents(in.Scenario, in.Definition, in.Agents); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidDefinition, err)
	}
	op := withSimDefaults(o)
	if in.Scenario.IsProbe() {
		if err := checkProbeDefinition(in); err != nil {
			return nil, err
		}
		return simulateProbe(ctx, op, in)
	}
	runs := max(in.Runs, 1)

	results := make([]scenario.Result, 0, runs)
	for i := 1; i <= runs; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		results = append(results, simulateRun(ctx, op, in, i))
	}
	rep := scenario.NewReport(in.Scenario.Name, scenario.DefinitionRef{
		ID: in.Definition.ID, Version: in.Definition.Version, Draft: len(in.Scenario.Definition) > 0,
	}, results)
	return redactReport(op, rep)
}

func kindName(workflow bool) string {
	if workflow {
		return "workflow"
	}
	return "agent"
}

// ErrUnknownPack is the refusal of a definition that names a pack no
// capability provides, by Simulate and by PutDefinition: input to fix.
var ErrUnknownPack = errors.New("workflow: unknown pack")

// checkPacks refuses a definition naming a pack nobody provides. Building a
// sandbox skips such a name, so a typo would otherwise surface only as a tool
// the agent's prompt never mentions, or in a simulation as confusing gaps.
func checkPacks(o Options, packs []string) error {
	known := map[string]bool{"sleep": true, "input": true}
	for _, c := range agentloop.DefaultCapabilities(nil, "") {
		known[c.Name] = true
	}
	for n := range o.Capabilities {
		known[n] = true
	}
	for n := range o.Effects {
		known[n] = true
	}
	for _, p := range packs {
		if known[p] {
			continue
		}
		names := make([]string, 0, len(known))
		for n := range known {
			names = append(names, n)
		}
		slices.Sort(names)
		return fmt.Errorf("%w: definition names pack %q, which no capability provides; known packs: %s",
			ErrUnknownPack, p, strings.Join(names, ", "))
	}
	return nil
}

// withSimDefaults is New's defaulting, for the options a simulation reads.
func withSimDefaults(o Options) *Options {
	if o.PhaseTimeout <= 0 {
		o.PhaseTimeout = 5 * time.Minute
	}
	if o.ApprovalTTL <= 0 {
		o.ApprovalTTL = 72 * time.Hour
	}
	if o.SimulationTimeout <= 0 {
		o.SimulationTimeout = defaultSimulationTimeout
	}
	return &o
}

// redactReport passes the whole report through the host's Redactor. The loop
// already redacts what it stores, but the report also holds what the scenario
// said and what packs returned, and it is handed to whoever asked: the last
// stop before it leaves is the one that cannot miss a field added later.
func redactReport(o *Options, rep *scenario.Report) (*scenario.Report, error) {
	if o.Redactor == nil {
		return rep, nil
	}
	b, err := json.Marshal(rep)
	if err != nil {
		return nil, fmt.Errorf("workflow: report: %w", err)
	}
	var out scenario.Report
	if err := json.Unmarshal(o.Redactor.ApplyBytes(b), &out); err != nil {
		// A report that cannot be redacted is withheld, not returned as is.
		return nil, fmt.Errorf("workflow: report could not be redacted: %w", err)
	}
	return &out, nil
}

// simReal says which handlers may run for real when nothing simulated a call:
// Compute functions that state no simulation position of their own, and not
// the model. In scripted mode the client behind ai() is the scenario's own,
// and a real ai() would eat the replies the agent's loop is waiting for.
// Read is never real here, so a pack's Read is a gap until a scenario or the
// pack answers it.
func simReal(sp sandbox.FuncSpec) bool {
	if sp.Class != sandbox.Compute || sp.Simulate != nil || sp.NoSimulation != "" {
		return false
	}
	return sp.Name != "ai" && sp.Name != "aiJSON"
}

// shadowReal is simReal for a shadow run. Compute is as in any simulation, and
// ai/aiJSON join it when the run has a real model: they spend money, so only a
// run that metered a client may free them, and only when the engine's own ai
// pack built them (ownAI): a host function that merely carries the name would
// otherwise run on a backend nobody meters. Read and External are left to the
// core, which frees one only when its pack declared it safe; Write and
// Irreversible stay false so no predicate here can free them.
func shadowReal(realModel bool, ownAI *atomic.Bool) func(sandbox.FuncSpec) bool {
	return func(sp sandbox.FuncSpec) bool {
		switch sp.Class {
		case sandbox.Read, sandbox.External:
			return true
		case sandbox.Compute:
			if sp.Name == "ai" || sp.Name == "aiJSON" {
				return realModel && ownAI != nil && ownAI.Load()
			}
			return simReal(sp)
		}
		return false
	}
}

func parseTenantPolicy(raw json.RawMessage) (tenantPolicy, error) {
	var p tenantPolicy
	if len(raw) == 0 {
		return p, nil
	}
	// As the engine reads tenants.policy: the simulation must judge by the
	// same rules, not by a stricter or looser reading of them.
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, fmt.Errorf("workflow: simulation policy: %w", err)
	}
	return p, nil
}

// seededEntropy is a run's source for script seeds. Each run gets its own
// reader: the loop reads it without a lock, and a shared one would make run 2
// see what run 1 left over.
func seededEntropy(seed int64) io.Reader {
	var key [32]byte
	binary.LittleEndian.PutUint64(key[:], uint64(seed))
	return mrand.NewChaCha8(key)
}

func newWorld(w map[string]json.RawMessage) (*sandbox.SimState, error) {
	seed := make(map[string]any, len(w))
	for k, raw := range w {
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, fmt.Errorf("world %q: %w", k, err)
		}
		seed[k] = v
	}
	return sandbox.NewSimState(seed)
}

// simulateRun is one run of the scenario. It never returns an error: a run
// that could not be carried out is a Result with status "error", so the
// report says what happened to the other runs too.
func simulateRun(ctx context.Context, o *Options, in SimulationInput, run int) scenario.Result {
	return simulateRunWith(ctx, o, in, run, simHooks{})
}

// simHooks are seams for tests that must look inside a run; production passes
// the zero value.
type simHooks struct {
	// wrapClient wraps the scripted model, to read what the loop sent it.
	wrapClient func(llm.Client) llm.Client
	// runVersion is what version() answers. Zero is the definition's own
	// version, which is what a run of it would have started with; a dry run of a
	// migration (a later phase) asks for the number the live instance holds.
	runVersion int
	// calls replaces the run's call cache, so a test can read the record a
	// run leaves behind: the loop forgets an ended script's rows, which is what
	// a replay reads back from the database.
	calls sandbox.CallCache
}

func simulateRunWith(ctx context.Context, o *Options, in SimulationInput, runNo int, h simHooks) scenario.Result {
	wall := time.Now()
	sc := in.Scenario
	def := in.Definition

	clock := scenario.NewClock(simStart(in))
	answers := scenario.NewAnswerer(sc)
	var judge *replayJudge
	if in.replayRun != nil {
		judge = newReplayJudge(in.replayRun)
	}
	model := scenario.NewScriptedLLM(sc.LLM)
	var realClient *countingClient
	if rm := in.realModel(); rm != nil {
		realClient = &countingClient{Client: rm.Client, usage: &usage{}, forDef: rm.ClientFor}
	}
	steps := agentloopmem.NewStepStore()
	rec := newSimRecorder(steps)
	rec.shadow = in.shadowRun != nil

	res := scenario.Result{Run: runNo, Status: scenario.StatusError}
	var (
		approvals []scenario.ApprovalEntry
		inputs    []scenario.InputEntry
		waiting   *scenario.WaitingForInfo
		answer    string
	)
	fail := func(format string, args ...any) {
		res.Status, res.Failure = scenario.StatusError, fmt.Sprintf(format, args...)
	}

	var world map[string]json.RawMessage
	var run *simRun
	var wfStage *effectStage
	func() {
		pol, err := parseTenantPolicy(in.Policy)
		if err != nil {
			fail("%v", err)
			return
		}
		st, err := newWorld(sc.World)
		if err != nil {
			fail("%v", err)
			return
		}
		defer func() { world = st.Snapshot() }()

		sessions := agentloopmem.NewSessionStore(clock.Now)
		sessions.Put(agentloop.Session{ID: simSession, Model: def.Model, SystemPrompt: def.sessionPrompt()})
		ag := Agent{ID: simSession, TenantID: simSession, DefinitionID: def.ID, DefinitionVersion: def.Version, RunVersion: def.Version}
		if h.runVersion > 0 {
			ag.RunVersion = h.runVersion
		}
		var client llm.Client = model
		if realClient != nil {
			client = realClient
		}
		if h.wrapClient != nil {
			client = h.wrapClient(client)
		}
		stage := &effectStage{}
		wfStage = stage
		run = &simRun{
			o: o, in: in, sc: sc, pol: pol, answers: answers, clock: clock, st: st,
			sessions: sessions, steps: steps, rec: rec, realClient: realClient,
		}
		if run.sigs, err = newSimSignals(o, sc, def); err != nil {
			fail("%v", err)
			return
		}
		var cache sandbox.CallCache = sandbox.NewMemoryCallCache()
		if h.calls != nil {
			cache = h.calls
		}
		var simulator sandbox.Simulator = answers
		wrapPolicy := rec.wrapPolicy
		entropy := seededEntropy(sc.SeedValue())
		if judge != nil {
			simulator = &replayAnswerer{inner: answers, run: in.replayRun, judge: judge, onAnswered: rec.markRecorded}
			wrapPolicy = func(p sandbox.Policy) sandbox.Policy { return judge.wrapPolicy(rec.wrapPolicy(p)) }
			entropy = replayEntropy(in.replayRun.Seed, entropy)
		}
		// Only a workflow names a language, and Simulate has refused one that
		// is not known; an agent's scripts are the loop's own.
		lang, err := languageOf(o, def)
		if err != nil {
			fail("%v", err)
			return
		}
		ownAI := &atomic.Bool{}
		l := buildLoop(o, ag, def, loopEnv{
			scripts:     lang.Scripts(),
			ownAI:       ownAI,
			client:      client,
			sessions:    sessions,
			steps:       steps,
			calls:       cache,
			grants:      sandbox.NewMemoryGrants(),
			history:     rec,
			rules:       func(context.Context) (tenantPolicy, error) { return pol, nil },
			stage:       stage,
			observer:    rec,
			simulation:  simulationFor(in, simulator, st, realClient != nil, ownAI),
			wrapBuilder: rec.wrapBuilder,
			wrapPolicy:  wrapPolicy,
			now:         clock.Now,
			entropy:     entropy,
		})

		ctx, cancel := context.WithTimeout(ctx, o.SimulationTimeout)
		defer cancel()

		req := agentloop.StepRequest{
			SessionID: simSession, Scope: agentloop.Scope{WorkspaceID: simScope(in)},
			OnEvent: rec.onEvent,
		}
		if judge != nil {
			req.OnEvent = func(ev agentloop.RunEvent) { rec.onEvent(ev); judge.onEvent(ev) }
		}
		if sc.Origin == scenario.OriginWebhook {
			// A webhook's start, for an agent or a workflow alike: the first
			// message is the constant and the data is state.input, and the
			// recorder holds it as the taint check's source, as the agent
			// row does in the engine.
			msg, state, err := startMessage(def, StartSpec{Input: sc.Input, Foreign: true})
			if err != nil {
				fail("%v", err)
				return
			}
			req.Message = msg
			req.InitialState = json.RawMessage(state.(string))
			red, rerr := redactJSONValues(o.Redactor, sc.Input)
			if rerr != nil {
				fail("the input cannot be stored redacted: %v", rerr)
				return
			}
			rec.foreign = []string{string(red)}
			if def.Kind == KindWorkflow {
				req.Script = lang.Program(def.Code)
				rec.authorCode = def.Code
			}
		} else if def.Kind == KindWorkflow {
			// The engine's own start: the input is the run's user step and
			// state.input, and the script is the definition's with the model
			// never asked. One function, so a simulated instance cannot start
			// differently from a real one.
			msg, state, err := startMessage(def, StartSpec{Input: sc.Input})
			if err != nil {
				fail("%v", err)
				return
			}
			req.Message, req.Script = msg, lang.Program(def.Code)
			rec.authorCode = def.Code
			if state != nil {
				req.InitialState = json.RawMessage(state.(string))
			}
		} else {
			req.Message = sc.InputText()
		}
		if len(sc.State) > 0 {
			b, err := json.Marshal(sc.State)
			if err != nil {
				fail("scenario state: %v", err)
				return
			}
			req.InitialState = b
		}
		out := run.drive(ctx, driveSpec{
			loop: l, req: req, def: def, stage: stage, followups: sc.Followups,
			approvals: &approvals, inputs: &inputs,
		})
		res.Status, res.Failure = out.status, out.failure
		res.Warnings = append(res.Warnings, out.warnings...)
		answer, waiting = out.answer, out.waiting
	}()

	if run != nil && len(run.sigs) > 0 && res.Status != scenario.StatusError {
		// Signals that arrive after the last signal() still reach the door.
		if err := run.admit(clock.Now().Sub(simStart(in)), nil); err != nil {
			fail("%v", err)
		}
	}
	res.Answer = answer
	res.WaitingFor = waiting
	res.Approvals, res.Inputs = approvals, inputs
	res.Signals = run.signalEntries()
	isEffect := func(name string) bool { _, ok := o.Effects[name]; return ok }
	res.Calls, res.Effects, res.Gaps = rec.report(isEffect)
	modelCalls := model.Calls()
	if realClient != nil {
		modelCalls += int(realClient.calls.Load())
	}
	if run != nil {
		modelCalls += run.merge(&res, isEffect)
	}
	if def.Kind == KindWorkflow {
		res.Stages = rec.stages()
		res.Branches = wfStage.branchEntries(def.Code)
		if res.Status == scenario.StatusCompleted && json.Valid([]byte(answer)) {
			// The program's return value, as the engine stores it in
			// agents.output; the same text is also the answer.
			res.Output, _ = clipRaw(json.RawMessage(answer))
		}
	}
	res.Unused = answers.Unused()
	if judge != nil && res.Status != scenario.StatusError {
		res.Replay = judge.verdict(def.Code, string(res.Status))
	}
	if run != nil {
		res.Unused = run.unusedAgents(res.Unused)
	}
	res.Model = scenario.ModelUsage{Calls: modelCalls}
	if realClient != nil {
		// Tokens of the real model; the engine fills CostMicros from its meter,
		// which prices them, so a shadow run reports one cost field.
		res.Model.InputTokens, res.Model.OutputTokens = int(realClient.inTokens.Load()), int(realClient.outTokens.Load())
	}
	res.Duration = scenario.Duration{SimulatedMs: clock.Now().Sub(simStart(in)).Milliseconds(), WallMs: time.Since(wall).Milliseconds()}
	res.World = clipWorld(world)
	res.Transcript = transcript(steps)

	ex := scenario.Evaluate(sc.Expect, &res)
	if unknown, known := rec.unknownNames(sc); unknown != nil {
		ex.Passed = false
		ex.Checks = append(ex.Checks, scenario.Check{
			Check: "scenario", Passed: false,
			Detail: fmt.Sprintf("no function named %s in this agent's sandbox (functions are keyed by name); it offers: %s",
				strings.Join(unknown, ", "), strings.Join(known, ", ")),
		})
	}
	res.Expect = &ex
	return res
}

// shadowRun is what makes a simulation a shadow run: where it may reach, whose
// tenant it is, which model it asks and when its source instance began.
type shadowRun struct {
	// TenantID is the Scope of every call, top-level and child, as production
	// uses: a real read is keyed to what the tenant owns, and a made-up
	// workspace would read (or write a cache entry for) nothing it has.
	TenantID string
	// Hosts are the hosts an External call may reach; each must already be one
	// the tenant allows, which the engine checks before the run is queued.
	Hosts []string
	// Client is the real model, metered by the caller. Nil leaves the agent on
	// the scenario's scripted replies, which a workflow's own script never
	// needs.
	Client llm.Client
	// ClientFor, when set, is the real model of one child: the engine's meter
	// prices a call by the definition that makes it, and a child has its own
	// pricing and its own cap, which the top-level definition's must not stand
	// in for (a workflow with no pricing would make every child free).
	ClientFor func(Definition) llm.Client
	// Start is when the source instance was created. The virtual clock begins
	// there, so Date.now() answers what it would have the day it ran and a
	// "due within 30 days" test reads the same.
	Start time.Time
}

// realModel is the model a run asks for real, shared by a shadow run and a
// probe: both meter their calls, and a child must be priced by its own
// definition, so the seam is the same.
type realModel struct {
	// Client is the real model, metered by the caller.
	Client llm.Client
	// ClientFor, when set, is the real model of one child (see shadowRun).
	ClientFor func(Definition) llm.Client
}

// realModel is what the run asks for real, if anything.
func (in SimulationInput) realModel() *realModel {
	switch {
	case in.probeRun != nil:
		return in.probeRun
	case in.shadowRun != nil && in.shadowRun.Client != nil:
		return &realModel{Client: in.shadowRun.Client, ClientFor: in.shadowRun.ClientFor}
	}
	return nil
}

// simStart is the virtual clock's start: the source instance's creation in a
// shadow run, else the scenario's.
func simStart(in SimulationInput) time.Time {
	if in.shadowRun != nil && !in.shadowRun.Start.IsZero() {
		return in.shadowRun.Start.UTC()
	}
	if in.replayRun != nil && !in.replayRun.Clock.IsZero() {
		return in.replayRun.Clock.UTC()
	}
	return in.Scenario.StartTime()
}

// simScope is the workspace every call is keyed to.
func simScope(in SimulationInput) string {
	if in.shadowRun != nil && in.shadowRun.TenantID != "" {
		return in.shadowRun.TenantID
	}
	return simSession
}

// simulationFor is the gate's simulation for a run and for each child of it.
func simulationFor(in SimulationInput, answers sandbox.Simulator, st *sandbox.SimState, realModel bool, ownAI *atomic.Bool) *sandbox.Simulation {
	sim := &sandbox.Simulation{Scenario: answers, State: st, Real: simReal}
	if in.shadowRun != nil {
		sim.Real = shadowReal(realModel, ownAI)
		sim.Shadow = &sandbox.Shadow{Reach: hostIn(in.shadowRun.Hosts)}
	} else if in.probeRun != nil {
		// No Shadow: a probe asks the real model about a made-up world, so no
		// Read or External is ever real, however its pack declared itself.
		sim.Real = probeReal(realModel, ownAI)
	}
	return sim
}

// hostIn is the Reach of a shadow run: a target passes only when its URL's host
// is, exactly, one the run names. It parses and compares the host and never
// searches the text, so https://ok.com@evil.com (host evil.com),
// https://ok.com.evil.com and https://evil.com/ok.com all fail. It is the
// comparison the tenant's allow_hosts rule makes, so a host the tenant would
// ask about is one the run does not reach.
func hostIn(hosts []string) func(string) bool {
	return func(target string) bool { return allHostsAllowed([]string{target}, hosts) }
}

// countingClient counts the model calls and tokens of a shadow run, top-level and
// children alike, so the report says how many the real model was asked.
type countingClient struct {
	llm.Client
	*usage
	forDef func(Definition) llm.Client
}

// usage is shared by the run's client and its children's, so the report adds
// them up.
type usage struct {
	calls     atomic.Int64
	inTokens  atomic.Int64
	outTokens atomic.Int64
}

// forChild is the client a child runs on: the run's own unless the host
// gave each definition one, counted into the same totals either way.
func (c *countingClient) forChild(def Definition) llm.Client {
	if c.forDef == nil {
		return c
	}
	return &countingClient{Client: c.forDef(def), usage: c.usage}
}

func (c *countingClient) record(r llm.CompletionResponse) {
	c.inTokens.Add(int64(r.InputTokens))
	c.outTokens.Add(int64(r.OutputTokens))
}

func (c *countingClient) Complete(ctx context.Context, req llm.CompletionRequest) (llm.CompletionResponse, error) {
	c.calls.Add(1)
	r, err := c.Client.Complete(ctx, req)
	c.record(r)
	return r, err
}

func (c *countingClient) Stream(ctx context.Context, req llm.CompletionRequest, f func(string)) (llm.CompletionResponse, error) {
	c.calls.Add(1)
	r, err := c.Client.Stream(ctx, req, f)
	c.record(r)
	return r, err
}

func cmpErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return errors.New("no reason given")
}

// resolveSuspension answers what the run waits for, the way the engine's
// Decide, ask and wake-up paths would. It returns the Resume to continue with;
// or done=true with the waiting info when the scenario has no answer, which is
// a result (the run is waiting) and not an error.
func resolveSuspension(o *Options, pol tenantPolicy, s *sandbox.Suspension, answers *scenario.Answerer, clock *scenario.Clock,
	approvals *[]scenario.ApprovalEntry, inputs *[]scenario.InputEntry) (next *agentloop.Resume, w *scenario.WaitingForInfo, done bool) {
	switch s.Reason {
	case sandbox.SuspendApproval, sandbox.SuspendReview:
		var p workflowApprovalPayload
		if err := json.Unmarshal(s.Payload, &p); err != nil {
			return nil, nil, true
		}
		roles := pol.approverRoles(p.Func, p.Class)
		if p.Role != "" {
			// The engine's settleApproval ignores the tenant's rules for a
			// question addressed to a role; the simulation must too, or a
			// scenario could pass here and be refused for real.
			roles = []string{p.Role}
		}
		for stage := 0; ; stage++ {
			// Each stage is a question of its own to the scenario: "expire" hands it
			// to the next role, and a list of answers goes through them.
			if stage > 0 {
				roles = append(slices.Clone(roles), p.Then[stage-1].Role)
			}
			entry := scenario.ApprovalEntry{
				Call: p.Func, Seq: int(s.Call.Seq), Index: s.Call.Index,
				Question: p.Question, Reason: p.Reason, Roles: roles,
			}
			wait := &scenario.WaitingForInfo{Kind: "approval", Call: p.Func, Question: p.Question, Reason: p.Reason, Roles: roles}
			ans, ok := answers.NextApproval(p.Func)
			if !ok {
				*approvals = append(*approvals, entry)
				return nil, wait, true
			}
			if ans.Role != "" && !slices.Contains(roles, ans.Role) {
				// The engine refuses a decision from someone who may not make it,
				// and the approval stays open; say who was needed.
				*approvals = append(*approvals, entry)
				wait.Reason += fmt.Sprintf(" (the scenario answered as role %q; this call needs one of: %s)", ans.Role, strings.Join(roles, ", "))
				return nil, wait, true
			}
			if len(ans.Edits) > 0 {
				var editable []string
				if p.Review {
					editable = p.Editable
				}
				edits, err := checkEdits(o.Redactor, redactJSONWith(o.Redactor, p.Args), editable, ans.Edits)
				if err != nil {
					*approvals = append(*approvals, entry)
					wait.Reason += fmt.Sprintf(" (the scenario's edits are refused: %v)", err)
					return nil, wait, true
				}
				ans.Edits = edits
				entry.Edited = slices.Sorted(maps.Keys(edits))
			}
			entry.Answer = ans.Decision
			*approvals = append(*approvals, entry)
			r := &agentloop.Resume{Call: s.Call}
			switch ans.Decision {
			case scenario.DecisionApprove:
				r.Kind = agentloop.ResumeGranted
			case scenario.DecisionDeny:
				r.Kind, r.Reason = agentloop.ResumeDenied, ans.Reason
			case scenario.DecisionExpire:
				// The time passes before the loop reads the clock for the resume,
				// so the script's clock and the report's duration both see it.
				ttl, _ := p.stageWait(stage, o.ApprovalTTL)
				clock.Advance(ttl)
				if stage < len(p.Then) {
					continue
				}
				r.Kind, r.Reason = agentloop.ResumeDenied, expiredReason
			case scenario.DecisionWithdraw:
				r.Kind, r.Reason = agentloop.ResumeDenied, withdrawnReason
				if p.Review {
					r.Reason = ans.Reason
				} else if ans.Reason != "" {
					r.Reason += ": " + ans.Reason
				}
			default:
				return nil, nil, true
			}
			if p.Review {
				value, err := json.Marshal(reviewAnswer{Approved: r.Kind == agentloop.ResumeGranted, Expired: ans.Decision == scenario.DecisionExpire,
					Withdrawn: ans.Decision == scenario.DecisionWithdraw, Reason: r.Reason, Edits: ans.Edits})
				if err != nil {
					return nil, nil, true
				}
				r.Kind, r.Reason, r.Value = agentloop.ResumeAnswered, "", redactJSONWith(o.Redactor, value)
			}
			return r, nil, false
		}

	case sandbox.SuspendInput:
		var q sandbox.InputRequestData
		if err := json.Unmarshal(s.Payload, &q); err != nil {
			return nil, nil, true
		}
		question := q.Message
		if question == "" {
			for _, x := range q.Questions {
				question += x.Question + "\n"
			}
			question = strings.TrimSpace(question)
		}
		raw, ok := answers.NextAsk(question)
		if !ok {
			return nil, &scenario.WaitingForInfo{Kind: "ask", Call: s.Call.Name, Question: question}, true
		}
		*inputs = append(*inputs, scenario.InputEntry{Question: question, Answer: raw})
		return &agentloop.Resume{Call: s.Call, Kind: agentloop.ResumeAnswered, Value: raw}, nil, false

	case sandbox.SuspendSleep:
		var p sandbox.SleepPayload
		if err := json.Unmarshal(s.Payload, &p); err != nil {
			return nil, nil, true
		}
		// Ms and not Until: Until was computed from the machine's clock.
		clock.Advance(time.Duration(p.Ms) * time.Millisecond)
		return &agentloop.Resume{Call: s.Call, Kind: agentloop.ResumeWoke}, nil, false
	}
	return nil, nil, true
}

func clipWorld(w map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(w))
	for k, v := range w {
		out[k], _ = clipRaw(v)
	}
	return out
}

func transcript(steps *agentloopmem.StepStore) []scenario.TranscriptEntry {
	all := steps.All(simSession)
	out := make([]scenario.TranscriptEntry, 0, len(all))
	for _, s := range all {
		out = append(out, scenario.TranscriptEntry{Seq: int(s.Seq), Type: s.StepType, Content: clipString(s.Content)})
	}
	return out
}
