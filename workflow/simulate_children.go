package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentloopmem"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/pgstore"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// simRun is what every loop of one simulated run shares: the scenario's
// answers, the clock, the world and the step store, and the children the
// workflow's waits have run so far. A child is a loop of its own, built by the
// same buildLoop as the engine's, so its policy, taint check and script check
// are the engine's too.
type simRun struct {
	o        *Options
	in       SimulationInput
	sc       *scenario.Scenario
	pol      tenantPolicy
	answers  *scenario.Answerer
	clock    *scenario.Clock
	st       *sandbox.SimState
	sessions *agentloopmem.SessionStore
	steps    *agentloopmem.StepStore
	// rec is the workflow's own recorder; a child has one of its own, because
	// the taint check reads a session's results and one list for both would
	// let a child see what its parent read as its own.
	rec *simRecorder

	agents []*simAgent
	byID   map[string]*simAgent
	runs   map[string]int
	models map[string]*scenario.ScriptedLLM
	called map[string]bool
	// seqUsed counts, per agent name, the spawns that took a `sequence` entry.
	seqUsed map[string]int
	// realClient is the real model of a shadow run; nil otherwise.
	realClient *countingClient
	// sigs are the scenario's signals and what became of each.
	sigs []*simSignal
}

// simAgent is one agent() a workflow made, and what the report needs of it.
type simAgent struct {
	entry     scenario.AgentEntry
	end       childEnd
	rec       *simRecorder
	approvals []scenario.ApprovalEntry
	inputs    []scenario.InputEntry
	gap       *scenario.Gap
	// never is a child a replay recorded as killed: it takes longer than any
	// wait that ended without it, so the recorded winner wins.
	never bool
	// pending is a child the recorded instance never saw end, because it was
	// killed while waiting for it: the wait that lists it stays suspended.
	pending bool
}

type driveSpec struct {
	loop      agentloop.Loop
	req       agentloop.StepRequest
	def       Definition
	stage     *effectStage
	followups []string
	approvals *[]scenario.ApprovalEntry
	inputs    *[]scenario.InputEntry
	// agent is the child this loop is, empty for the run's own.
	agent string
}

// driveOut is how a loop ended. status is a scenario status, error included
// for a run the driver could not carry out.
type driveOut struct {
	status, answer, failure string
	waiting                 *scenario.WaitingForInfo
	warnings                []string
}

// drive steps a loop until it ends or waits for something nobody answered:
// the one driver of the workflow and of every child, so a child is resumed,
// bounded and classified exactly as the run is.
func (r *simRun) drive(ctx context.Context, d driveSpec) driveOut {
	var out driveOut
	fail := func(format string, args ...any) driveOut {
		out.status, out.failure = scenario.StatusError, fmt.Sprintf(format, args...)
		return out
	}
	followups := d.followups
	for n := 0; ; n++ {
		if n >= maxSimSteps {
			return fail("the run took more than %d steps and was stopped", maxSimSteps)
		}
		sr, err := d.loop.Step(ctx, d.req)
		d.req.Message, d.req.InitialState, d.req.Script, d.req.Resume = "", nil, "", nil
		if err != nil && ctx.Err() != nil {
			return fail("the run was stopped after %s of real time (Options.SimulationTimeout): %v", r.o.SimulationTimeout, ctx.Err())
		}
		// Attempt equals MaxAttempts: nothing is retried, so a scripted
		// model that runs dry or a store that fails ends the run instead
		// of looping on a log that will not change.
		v := classify(classifyInput{Res: sr, Err: err, Attempt: 1, MaxAttempts: 1})
		switch v.Action {
		case actRetry, actSnooze, actStop, actClearResume:
			return fail("the run could not continue: %v", cmpErr(v.Err, err))
		}
		switch v.Status {
		case StatusRunning:
			continue
		case StatusCompleted:
			out.answer = sr.FinalText
			if len(followups) > 0 {
				d.req.Message, followups = followups[0], followups[1:]
				continue
			}
			// The engine completes an agent whose answer stays wrong after
			// its corrections (the core accepts it with a warning), so the
			// simulation must too, or it would report an outcome production
			// never reaches. The warning keeps it visible; turning it into
			// a failure is delivery's rule, for the caller of agent(), and a
			// child's delivery is judged in the parent's wait.
			if d.agent == "" {
				if _, err := ParseOutput(d.def, out.answer); err != nil {
					out.warnings = append(out.warnings, "the answer does not match the output schema: "+err.Error())
				}
			}
			out.status = scenario.StatusCompleted
			return out
		case StatusPaused:
			out.status, out.failure = scenario.StatusPaused, v.Reason
			return out
		case StatusFailed:
			out.status, out.failure = scenario.StatusFailed, v.Failure
			return out
		case StatusWaiting, StatusSleeping:
			if v.Suspension.Reason == sandbox.SuspendEvent {
				var next *agentloop.Resume
				var stop *driveOut
				mode, _ := waitMode(v.Suspension)
				if mode == waitModeConnection {
					// Only a shadow run meets it: it reads production for real.
					var p waitPayload
					_ = json.Unmarshal(v.Suspension.Payload, &p)
					return fail("%s needs the connection %s to be signed in again: %s", v.Suspension.Call.Name, p.Connection, r.o.Redactor.Apply(p.Error))
				}
				if mode == waitModeSignal {
					next, stop = r.resolveSignal(v.Suspension)
					if stop != nil && stop.waiting != nil && d.agent != "" {
						stop.waiting.Agent = d.agent
					}
				} else {
					next, stop = r.resolveWait(ctx, v.Suspension, d.stage)
				}
				if stop != nil {
					stop.answer, stop.warnings = out.answer, out.warnings
					return *stop
				}
				d.req.Resume = next
				continue
			}
			next, w, done := resolveSuspension(r.o, r.pol, v.Suspension, r.answers, r.clock, d.approvals, d.inputs)
			if done {
				if w == nil {
					return fail("the run stopped at a suspension the simulator cannot answer: %s", v.Suspension.Reason)
				}
				if d.agent != "" {
					w.Agent = d.agent
				}
				out.status, out.waiting = scenario.StatusWaiting, w
				return out
			}
			d.req.Resume = next
		default:
			return fail("the run ended in status %q, which a simulation does not know", v.Status)
		}
	}
}

// resolveWait answers a wait for agents the way the engine's commit would once
// they ended: it runs or stubs each child the wait lists, decides the wait with
// the engine's own rule (waitDecision) and delivers what evaluateWait delivers
// (childEnd.result, unfinishedChildResult and deliveredValue are theirs). A nil
// resume with a stop is a run that ends here instead: a child that waits for a
// person nobody answered, or that the simulator could not carry out.
//
// The children a wait lists start together, so each runs from the same virtual
// instant and takes as long as its own sleeps: after it ran, the clock goes
// back to where the wait began, and when the wait is decided it moves on to
// the instant of the decision (the slowest child for all, the quickest for
// race, the timeout when that came first). That is what makes timeout_ms mean
// something in a simulation: a child that sleeps past it is killed, as the
// engine's deadline kills it.
//
// race: the winner is the child that ends first in virtual time, and the first
// listed among equals. Every branch runs to its end, so the report shows what
// a loser could have done before the real run killed it (its calls and effects
// are in the report; its agents entry says killed).
func (r *simRun) resolveWait(ctx context.Context, s *sandbox.Suspension, stage *effectStage) (*agentloop.Resume, *driveOut) {
	var p waitPayload
	if err := json.Unmarshal(s.Payload, &p); err != nil || (p.Mode != waitModeAll && p.Mode != waitModeRace && p.Mode != waitModeCancel) {
		return nil, &driveOut{status: scenario.StatusError, failure: fmt.Sprintf("the run stopped at a wait the simulator cannot read (mode %q): %v", p.Mode, err)}
	}
	spawns := map[string]stagedSpawn{}
	for _, sp := range stage.stagedSpawns() {
		spawns[sp.ID] = sp
	}
	t0 := r.clock.Now()
	type slot struct {
		a   *simAgent
		dur time.Duration
	}
	slots := make([]slot, len(p.Children))
	for i, id := range p.Children {
		sp, ok := spawns[id]
		if !ok {
			continue
		}
		if p.Mode == waitModeCancel {
			// Cancelled before it ever ran: nothing to run, and nothing the
			// scenario was asked.
			slots[i].a = r.cancelled(sp)
			continue
		}
		_, ran := r.byID[id]
		a, stop := r.child(ctx, sp)
		if stop != nil {
			return nil, stop
		}
		slots[i].a = a
		if !ran {
			slots[i].dur = r.clock.Now().Sub(t0)
			r.clock.Set(t0)
			if a.pending {
				slots[i].dur = neverEnds
			} else if a.never && (p.Mode != waitModeAll || p.TimeoutMs > 0) {
				// Stubbed children all end at duration 0, so a race would go
				// to whoever is listed first, which a replay must not let a
				// recorded loser be: production's winner may be a later branch.
				slots[i].dur = neverEnds
			}
		}
	}
	ended := make([]bool, len(p.Children))
	var decided time.Duration
	first := true
	for i, sl := range slots {
		if sl.a == nil {
			ended[i] = true
			continue
		}
		ended[i] = p.Mode != waitModeCancel
		switch {
		case first:
			decided, first = sl.dur, false
		case p.Mode == waitModeRace && sl.dur < decided:
			decided = sl.dur
		case p.Mode == waitModeAll && sl.dur > decided:
			decided = sl.dur
		}
	}
	for _, sl := range slots {
		if sl.a != nil && sl.a.pending && decided >= neverEnds {
			// Production's wait was never decided (its parent was killed in it),
			// and a decision here would be one it never made: stay suspended.
			return nil, &driveOut{status: scenario.StatusWaiting, waiting: &scenario.WaitingForInfo{Kind: "agents", Call: "wf.wait", Agent: sl.a.end.Name}}
		}
	}
	timedOut := false
	if p.TimeoutMs > 0 && p.Mode != waitModeCancel && !first {
		if limit := time.Duration(p.TimeoutMs) * time.Millisecond; decided > limit {
			timedOut, decided = true, limit
		}
	}
	// Where the wait is decided in time: a child has ended by then or it has
	// not, and only the ones that have are read.
	for i, sl := range slots {
		if sl.a != nil && p.Mode != waitModeCancel {
			ended[i] = sl.dur <= decided
		}
	}
	if p.Mode == waitModeCancel {
		decided = 0
	}
	_, winner := waitDecision(p.Mode, ended, timedOut)
	if p.Mode == waitModeRace && winner >= 0 {
		// A child that ended at the same instant as the winner is a loser all
		// the same: the script is given only the winner's value, so the two
		// readings cannot be told apart, and the report is the clearer for
		// saying that exactly one branch won.
		for i, sl := range slots {
			if i != winner && sl.a != nil {
				ended[i] = false
			}
		}
	}
	results := make([]map[string]any, 0, len(p.Children))
	for i, id := range p.Children {
		sl := slots[i]
		switch {
		case sl.a == nil:
			results = append(results, unknownChildResult(id))
		case !ended[i]:
			r.killed(sl.a, p.Mode, timedOut)
			results = append(results, unfinishedChildResult(id, sl.a.end.Name, p.Mode, timedOut))
		default:
			res := sl.a.end.result()
			if sl.a.end.Status == StatusCompleted {
				if ok, _ := res["ok"].(bool); !ok {
					// The child ended well and its answer was refused at delivery
					// (the output schema): the report says why the script threw.
					sl.a.entry.Failure, _ = res["error"].(string)
				}
			}
			results = append(results, res)
		}
	}
	r.clock.Set(t0.Add(decided))
	value, err := deliveredValue(p.Mode, results, winner, timedOut)
	if err != nil {
		return nil, &driveOut{status: scenario.StatusError, failure: fmt.Sprintf("the value of a wait cannot be built: %v", err)}
	}
	return &agentloop.Resume{Call: s.Call, Kind: agentloop.ResumeDelivered, Value: r.redactDelivered(value)}, nil
}

// redactDelivered is what the script sees of a delivery, as the engine's
// deliveredResume: what is stored, which is the redacted value.
func (r *simRun) redactDelivered(value json.RawMessage) json.RawMessage {
	// Value by value, as the engine's deliveredResume: redacting the bytes of
	// the whole document would swap all of it for a marker whenever a secret
	// that is a number broke it.
	return redactJSONWith(r.o.Redactor, value)
}

// waitMode reads the mode of a SuspendEvent's payload; an unreadable one is
// left to resolveWait, which says so.
func waitMode(s *sandbox.Suspension) (string, error) {
	var p struct {
		Mode string `json:"mode"`
	}
	err := json.Unmarshal(s.Payload, &p)
	return p.Mode, err
}

// cancelled records a child the script gave up on before it ran. It is neither
// run nor a gap: the scenario's answer for it is marked as asked, so a typo in
// its name still shows as unused and a right name does not.
func (r *simRun) cancelled(sp stagedSpawn) *simAgent {
	if a, ok := r.byID[sp.ID]; ok {
		return a
	}
	if r.byID == nil {
		r.byID, r.runs, r.models, r.called = map[string]*simAgent{}, map[string]int{}, map[string]*scenario.ScriptedLLM{}, map[string]bool{}
	}
	a := &simAgent{entry: scenario.AgentEntry{Name: sp.Name, Source: scenario.AgentStub}}
	a.end = childEnd{ID: sp.ID, Name: sp.Name}
	r.agents = append(r.agents, a)
	r.byID[sp.ID] = a
	r.called[sp.Name] = true
	if r.sc.Agents[sp.Name].Sequence != nil {
		// In production a cancelled child did start and was killed, so it held
		// its place in spawn order; skipping it would hand its entry to the next.
		if r.seqUsed == nil {
			r.seqUsed = map[string]int{}
		}
		r.seqUsed[sp.Name]++
	}
	return a
}

// neverEnds is how long a recorded-killed child takes in a replay: longer than
// any recorded wait or timeout, short enough that the clock does not overflow
// when every child of a wait is one.
const neverEnds = 100 * 365 * 24 * time.Hour

// killed marks a child the wait ended without as the engine's kill would.
func (r *simRun) killed(a *simAgent, mode string, timedOut bool) {
	why, _ := unfinishedChildResult(a.end.ID, a.end.Name, mode, timedOut)["error"].(string)
	a.entry.Status, a.entry.Failure = scenario.StatusKilled, why
	a.end.Status, a.end.Failure, a.end.Output = StatusKilled, why, nil
}

// child answers one agent() of the workflow: from the scenario's stub, from a
// run of the agent's own definition, or with a gap when the scenario said
// nothing. A child is answered once however often a wait lists it.
func (r *simRun) child(ctx context.Context, sp stagedSpawn) (*simAgent, *driveOut) {
	if a, ok := r.byID[sp.ID]; ok {
		return a, nil
	}
	if r.byID == nil {
		r.byID, r.runs, r.models, r.called = map[string]*simAgent{}, map[string]int{}, map[string]*scenario.ScriptedLLM{}, map[string]bool{}
	}
	if r.seqUsed == nil {
		r.seqUsed = map[string]int{}
	}
	def, haveDef := r.in.Agents[sp.Name]
	if !haveDef {
		def = Definition{ID: sp.Name, Kind: KindAgent}
	}
	a := &simAgent{entry: scenario.AgentEntry{Name: sp.Name}}
	a.end = childEnd{ID: sp.ID, Name: sp.Name, Def: def}
	r.agents = append(r.agents, a)
	r.byID[sp.ID] = a

	ans, answered := r.sc.Agents[sp.Name]
	r.called[sp.Name] = true
	switch {
	case answered && len(ans.LLM) > 0:
		if !haveDef {
			return nil, &driveOut{status: scenario.StatusError, failure: fmt.Sprintf("the scenario runs agent %q with llm:, but no definition for it was given", sp.Name)}
		}
		return a, r.runChild(ctx, a, sp, def, ans)
	case shadowOwnModel(r, haveDef, answered, ans):
		// A shadow run is asked what the new version does with a real input,
		// so a child nobody stubbed runs, on the real model: a gap here would
		// hide everything the child would have done.
		return a, r.runChild(ctx, a, sp, def, ans)
	case answered && ans.Sequence != nil:
		// Consumed here, once per spawn id (the byID check above returns early
		// on a re-run after a wait), so the Nth agent() the workflow starts
		// gets the Nth entry however often a wait lists it. A race() with
		// stubbed children picks the first listed as winner (all take no
		// time), so a replay must map race losers to their recorded entries
		// by spawn order, not by who won.
		n := r.seqUsed[sp.Name]
		r.seqUsed[sp.Name] = n + 1
		if n >= len(ans.Sequence) {
			why := fmt.Sprintf("agent %q was started %d times, but its sequence has %d answers; add one to agents.%s.sequence", sp.Name, n+1, len(ans.Sequence), sp.Name)
			a.entry.Source, a.entry.Status, a.entry.Failure = scenario.AgentMissing, scenario.StatusFailed, why
			a.end.Status, a.end.Failure = StatusFailed, why
			a.gap = &scenario.Gap{Name: "agent:" + sp.Name, Seq: int(sp.Seq), Index: sp.Index, Why: why}
			break
		}
		one := ans.Sequence[n]
		if one.Pending {
			a.pending = true
			a.entry.Source, a.entry.Status = scenario.AgentStub, scenario.StatusWaiting
			a.end.Status = StatusRunning
		} else if one.Never || one.Killed {
			why := "the agent was killed before it ended"
			if one.Error != nil {
				why = *one.Error
			}
			a.never = one.Never
			a.entry.Source, a.entry.Status, a.entry.Failure = scenario.AgentStub, scenario.StatusKilled, why
			a.end.Status, a.end.Failure = StatusKilled, why
		} else if one.Error != nil {
			a.entry.Source, a.entry.Status, a.entry.Failure = scenario.AgentStub, scenario.StatusFailed, *one.Error
			a.end.Status, a.end.Failure = StatusFailed, *one.Error
		} else {
			text := stubText(one.Returns)
			a.entry.Source, a.entry.Status, a.entry.Answer = scenario.AgentStub, scenario.StatusCompleted, text
			a.end.Status, a.end.Output = StatusCompleted, &text
		}
	case answered && ans.Error != nil:
		a.entry.Source, a.entry.Status, a.entry.Failure = scenario.AgentStub, scenario.StatusFailed, *ans.Error
		a.end.Status, a.end.Failure = StatusFailed, *ans.Error
	case answered && ans.Returns != nil:
		text := stubText(ans.Returns)
		a.entry.Source, a.entry.Status, a.entry.Answer = scenario.AgentStub, scenario.StatusCompleted, text
		a.end.Status, a.end.Output = StatusCompleted, &text
	default:
		why := fmt.Sprintf("agent %q has no answer in this simulation; give it under agents: (returns, error or llm)", sp.Name)
		a.entry.Source, a.entry.Status, a.entry.Failure = scenario.AgentMissing, scenario.StatusFailed, why
		a.end.Status, a.end.Failure = StatusFailed, why
		a.gap = &scenario.Gap{Name: "agent:" + sp.Name, Seq: int(sp.Seq), Index: sp.Index, Why: why}
	}
	return a, nil
}

// shadowOwnModel says a child runs on the shadow run's real model: it has its
// definition, nobody stubbed it, and the scenario gave it no replies of its own.
func shadowOwnModel(r *simRun, haveDef, answered bool, ans scenario.AgentAnswer) bool {
	return r.realClient != nil && haveDef && !(answered && (ans.Error != nil || ans.Returns != nil || len(ans.LLM) > 0 || ans.Sequence != nil))
}

// stubText is the answer a stub stands for. A child's answer is text, so a
// string is that text and any other JSON is its text as written, which the
// output schema of the child, when it has one, parses back.
func stubText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var b bytes.Buffer
	if json.Compact(&b, raw) != nil {
		return string(raw)
	}
	return b.String()
}

// runChild runs the agent with its own definition and the scenario's replies
// for its model. What the child does outside the model (its functions, the
// policy, approvals, the clock, the world) is the run's: one scenario says
// what the world answers.
func (r *simRun) runChild(ctx context.Context, a *simAgent, sp stagedSpawn, def Definition, ans scenario.AgentAnswer) *driveOut {
	n := r.runs[sp.Name] + 1
	r.runs[sp.Name] = n
	session := fmt.Sprintf("%s/%s/%d", simSession, sp.Name, n)
	a.entry.Source = scenario.AgentSimulated

	// The engine's own start of the child: the same first message as the one
	// its parent's commit writes.
	msg, state, err := startMessage(def, StartSpec{Input: sp.Input})
	if err != nil {
		return &driveOut{status: scenario.StatusError, failure: fmt.Sprintf("agent %q cannot start: %v", sp.Name, err)}
	}
	var model llm.Client
	// ai() is freed only for a child whose model really is the real client:
	// freed on a scripted child it would spend that child's scripted replies.
	childOnRealClient := len(ans.LLM) == 0 && r.realClient != nil
	if childOnRealClient {
		model = r.realClient.forChild(def)
	} else {
		scripted := r.models[sp.Name]
		if scripted == nil {
			scripted = scenario.NewScriptedLLM(ans.LLM)
			r.models[sp.Name] = scripted
		}
		model = scripted
	}
	rec := newSimRecorder(r.steps)
	rec.shadow = r.in.shadowRun != nil
	a.rec = rec
	r.sessions.Put(agentloop.Session{ID: session, Model: def.Model, SystemPrompt: def.sessionPrompt()})
	// ParentID and ParentSources are what the taint check reads to treat the
	// first message as foreign text and to count what the workflow read as
	// read by the child: the same fields the engine fills from the child's row.
	ag := Agent{ID: session, TenantID: simSession, DefinitionID: def.ID, DefinitionVersion: def.Version,
		ParentID: simSession, ParentSources: sp.Sources}
	stage := &effectStage{}
	ownAI := &atomic.Bool{}
	l := buildLoop(r.o, ag, def, loopEnv{
		ownAI:       ownAI,
		client:      model,
		sessions:    r.sessions,
		steps:       r.steps,
		calls:       sandbox.NewMemoryCallCache(),
		grants:      sandbox.NewMemoryGrants(),
		history:     childHistory{self: session, selfRec: rec, parent: simSession, parentRec: r.rec},
		rules:       func(context.Context) (tenantPolicy, error) { return r.pol, nil },
		stage:       stage,
		observer:    rec,
		simulation:  simulationFor(r.in, r.answers, r.st, childOnRealClient, ownAI),
		wrapBuilder: rec.wrapBuilder,
		wrapPolicy:  rec.wrapPolicy,
		now:         r.clock.Now,
		entropy:     seededEntropy(r.sc.SeedValue() + int64(len(r.agents))),
	})
	req := agentloop.StepRequest{
		SessionID: session, Scope: agentloop.Scope{WorkspaceID: simScope(r.in)},
		OnEvent: rec.onEvent, Message: msg,
	}
	if state != nil {
		req.InitialState = json.RawMessage(state.(string))
	}
	out := r.drive(ctx, driveSpec{loop: l, req: req, def: def, stage: stage, approvals: &a.approvals, inputs: &a.inputs, agent: sp.Name})
	switch out.status {
	case scenario.StatusCompleted:
		a.entry.Status, a.entry.Answer = scenario.StatusCompleted, out.answer
		a.end.Status, a.end.Output = StatusCompleted, &out.answer
		return nil
	case scenario.StatusFailed:
		a.entry.Status, a.entry.Failure = scenario.StatusFailed, out.failure
		a.end.Status, a.end.Failure = StatusFailed, out.failure
		return nil
	case scenario.StatusWaiting:
		a.entry.Status = scenario.StatusWaiting
	case scenario.StatusPaused:
		// A paused child is neither ended nor answered; the run stops there,
		// as the workflow would wait for it.
		a.entry.Status, a.entry.Failure = scenario.StatusWaiting, out.failure
		out.status = scenario.StatusPaused
		out.failure = fmt.Sprintf("agent %q is paused: %s", sp.Name, out.failure)
	default:
		a.entry.Status, a.entry.Failure = scenario.StatusFailed, out.failure
		out.failure = fmt.Sprintf("agent %q: %s", sp.Name, out.failure)
	}
	return &out
}

// childHistory is the taint check's history for a child: its own results and
// its parent's, each from its own recorder, read by session as pack_calls is.
type childHistory struct {
	self, parent       string
	selfRec, parentRec *simRecorder
}

var _ taintHistory = childHistory{}

func (h childHistory) CallResults(ctx context.Context, session string, names []string, limit int) ([]pgstore.CallResult, error) {
	switch session {
	case h.self:
		return h.selfRec.CallResults(ctx, session, names, limit)
	case h.parent:
		return h.parentRec.CallResults(ctx, session, names, limit)
	}
	return nil, errors.New("workflow: a simulated child read the history of a session it has no part in: " + session)
}

func (h childHistory) HumanTexts(ctx context.Context, session string) ([]string, error) {
	return h.selfRec.HumanTexts(ctx, session)
}

func (h childHistory) ReviewEdits(ctx context.Context, session string) ([]pgstore.ReviewEdit, error) {
	if session == h.parent {
		return h.parentRec.ReviewEdits(ctx, session)
	}
	return h.selfRec.ReviewEdits(ctx, session)
}

func (h childHistory) ForeignInputs(ctx context.Context, session string) ([]string, error) {
	switch session {
	case h.self:
		return h.selfRec.ForeignInputs(ctx, session)
	case h.parent:
		return h.parentRec.ForeignInputs(ctx, session)
	}
	return nil, errors.New("workflow: a simulated child read the foreign input of a session it has no part in: " + session)
}

// merge adds what the children did to the run's result and returns how many
// model calls they made. Their calls, effects, approvals and gaps are tagged
// with the agent's name: an expectation on effects or never must see what a
// child did, as it would see a send made by the agent that ran it.
func (r *simRun) merge(res *scenario.Result, isEffect func(string) bool) int {
	for _, a := range r.agents {
		res.Agents = append(res.Agents, a.entry)
		if a.gap != nil {
			res.Gaps = append(res.Gaps, *a.gap)
		}
		for _, ap := range a.approvals {
			ap.Agent = a.entry.Name
			res.Approvals = append(res.Approvals, ap)
		}
		for _, in := range a.inputs {
			in.Agent = a.entry.Name
			res.Inputs = append(res.Inputs, in)
		}
		if a.rec == nil {
			continue
		}
		calls, effects, gaps := a.rec.report(isEffect)
		for _, c := range calls {
			c.Agent = a.entry.Name
			res.Calls = append(res.Calls, c)
		}
		for _, e := range effects {
			e.Agent = a.entry.Name
			res.Effects = append(res.Effects, e)
		}
		for _, g := range gaps {
			g.Agent = a.entry.Name
			res.Gaps = append(res.Gaps, g)
		}
		r.rec.absorb(a.rec)
	}
	n := 0
	for _, m := range r.models {
		n += m.Calls()
	}
	return n
}

// unusedAgents adds the scenario's agent answers no agent() asked for, like
// unused functions: a typo in a name would otherwise hide as a gap.
func (r *simRun) unusedAgents(unused []string) []string {
	var extra []string
	for name, ans := range r.sc.Agents {
		if !r.called[name] {
			extra = append(extra, "agents."+name)
			continue
		}
		for i := r.seqUsed[name]; i < len(ans.Sequence); i++ {
			extra = append(extra, fmt.Sprintf("agents.%s.sequence[%d]", name, i))
		}
	}
	if len(extra) == 0 {
		return unused
	}
	unused = append(unused, extra...)
	sort.Strings(unused)
	return unused
}

// checkSimAgents refuses a scenario whose agents: name an agent the workflow
// does not declare, or run one it has no definition for. A name that matched
// nothing would leave its answer unused and the real call a gap, which reads
// as a missing answer and not as a misspelling.
func checkSimAgents(sc *scenario.Scenario, def Definition, defs map[string]Definition) error {
	declared := make([]string, 0, len(def.Agents))
	for n := range def.Agents {
		declared = append(declared, n)
	}
	sort.Strings(declared)
	names := make([]string, 0, len(sc.Agents))
	for n := range sc.Agents {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if _, ok := def.Agents[n]; !ok {
			return fmt.Errorf("agents.%s: the workflow %s does not declare an agent %q (it declares: %s)", n, def.ID, n, strings.Join(declared, ", "))
		}
		if len(sc.Agents[n].LLM) > 0 {
			if _, ok := defs[n]; !ok {
				return fmt.Errorf("agents.%s: llm: runs the agent, and no definition of %q was given (--definitions DIR holds it, or the API snapshots it)", n, n)
			}
		}
	}
	return nil
}
