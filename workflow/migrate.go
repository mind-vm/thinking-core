package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"sync"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentloopmem"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
)

// A waiting instance runs the script it was started with, not its definition's
// current code: the script is a step of its log, and a resumed run re-runs
// that stored step from the top, answering every call before the wait from the
// call cache. Moving an instance to a newer version therefore means rewriting
// that step, and the rewrite is only safe if the new code, run the same way,
// makes the very calls the cache holds and stops at the very wait the
// instance is stopped at. This file is the proof: it runs the new code over a
// copy of the instance's log and reports whether that holds. It writes nothing.

// maxMigrationInstances bounds one plan, so that a request is as long as its
// answer is to read. A bigger fleet is migrated in several requests.
const maxMigrationInstances = 200

// MigrationSpec asks for instances of one definition to be moved from one
// version to another.
type MigrationSpec struct {
	Definition string
	From, To   int
	// Instances are the instances to consider; empty is every live instance of
	// the definition that runs From.
	Instances []string
	// DryRun is read by whatever applies a plan. PlanMigration never writes,
	// so it plans the same either way.
	DryRun bool
	By     Actor
}

// The outcomes of one instance's plan.
const (
	// MigrationMigratable: the new code makes the calls the instance's cache
	// holds and waits where it waits.
	MigrationMigratable = "migratable"
	// MigrationDivergent: it does not; At says where, when that is a call.
	MigrationDivergent = "divergent"
	// MigrationSkipped: the instance is not in a state to be judged.
	MigrationSkipped = "skipped"
)

// Divergence is the first place the new code leaves the recorded run.
type Divergence struct {
	// Index is the call's position in the script's calls.
	Index int `json:"index"`
	// Was is what the recorded run had there, Now what the new code does.
	Was string `json:"was"`
	Now string `json:"now"`
	// Line and Col are the call's position in the new code as its author
	// wrote it; zero when the new code never reached a call there.
	Line int `json:"line,omitempty"`
	Col  int `json:"col,omitempty"`
}

// MigrationResult is the plan for one instance.
type MigrationResult struct {
	InstanceID string      `json:"instance_id"`
	Outcome    string      `json:"outcome"`
	Reason     string      `json:"reason"`
	At         *Divergence `json:"at,omitempty"`
	// Version is the instance's row version the plan was made against. An
	// apply that writes only if the row is still at it cannot rewrite a log
	// that moved since the proof.
	Version int64 `json:"version,omitempty"`
}

// PlanMigration runs the dry run for every instance the spec names. A problem
// with one instance is its result; an error is for a request that cannot be
// answered at all (an unknown version, a database that does not respond).
func (e *Engine) PlanMigration(ctx context.Context, tenant string, spec MigrationSpec) ([]MigrationResult, error) {
	if spec.Definition == "" || spec.From <= 0 || spec.To <= 0 || spec.From == spec.To {
		return nil, fmt.Errorf("%w: a migration names a definition and two different versions of it", ErrInvalid)
	}
	if len(spec.Instances) > maxMigrationInstances {
		return nil, fmt.Errorf("%w: %d instances is more than one migration takes (%d); send them in parts", ErrInvalid, len(spec.Instances), maxMigrationInstances)
	}
	from, err := loadDefinition(ctx, e.pool, tenant, spec.Definition, spec.From)
	if err != nil {
		return nil, err
	}
	to, err := loadDefinition(ctx, e.pool, tenant, spec.Definition, spec.To)
	if err != nil {
		return nil, err
	}
	if from.Kind != KindWorkflow || to.Kind != KindWorkflow {
		return nil, fmt.Errorf("%w: only a workflow's waiting instances can be migrated; an agent's script is whatever its model wrote", ErrInvalid)
	}

	ids := spec.Instances
	if len(ids) == 0 {
		if ids, err = e.liveInstances(ctx, tenant, spec.Definition, spec.From); err != nil {
			return nil, err
		}
	}
	out := make([]MigrationResult, 0, len(ids))
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, err := e.planOne(ctx, tenant, id, spec, to)
		if err != nil {
			return nil, err
		}
		out = append(out, res)
	}
	return out, nil
}

// liveInstances are the instances of a version that have not ended, running
// ones included: they are reported as skipped, so the person who asked sees
// they were looked at and can ask again once they wait.
func (e *Engine) liveInstances(ctx context.Context, tenant, definition string, version int) ([]string, error) {
	rows, err := e.pool.Query(ctx,
		`SELECT id::text FROM agents
		 WHERE tenant_id = $1 AND definition_id = $2 AND definition_version = $3
		   AND status NOT IN ('completed', 'failed', 'killed')
		 ORDER BY created_at, id LIMIT $4`, tenant, definition, version, maxMigrationInstances+1)
	if err != nil {
		return nil, fmt.Errorf("workflow: list instances to migrate: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("workflow: list instances to migrate: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) > maxMigrationInstances {
		return nil, fmt.Errorf("%w: more than %d live instances run version %d; name the ones to migrate", ErrInvalid, maxMigrationInstances, version)
	}
	return ids, nil
}

func skipped(id, why string) MigrationResult {
	return MigrationResult{InstanceID: id, Outcome: MigrationSkipped, Reason: why}
}

// planOne decides whether an instance can be judged at all, and judges it.
func (e *Engine) planOne(ctx context.Context, tenant, id string, spec MigrationSpec, to Definition) (MigrationResult, error) {
	ag, err := loadAgent(ctx, e.pool, id)
	if errors.Is(err, ErrNotFound) || (err == nil && ag.TenantID != tenant) {
		// Another tenant's instance looks the same as none.
		return skipped(id, "no such instance"), nil
	}
	if err != nil {
		return MigrationResult{}, err
	}
	switch {
	case ag.DefinitionID != spec.Definition:
		return skipped(id, fmt.Sprintf("it is an instance of %s, not %s", ag.DefinitionID, spec.Definition)), nil
	case ag.DefinitionVersion != spec.From:
		return skipped(id, fmt.Sprintf("it runs version %d, not %d", ag.DefinitionVersion, spec.From)), nil
	case to.RetiredAt != nil:
		return skipped(id, fmt.Sprintf("version %d was killed and takes no more instances", spec.To)), nil
	}
	switch ag.Status {
	case StatusCompleted, StatusFailed, StatusKilled:
		return skipped(id, "it has ended"), nil
	case StatusCreated, StatusRunning:
		return skipped(id, "it is running: a script that is running is not stopped at a wait to compare; try again once it waits"), nil
	}
	if len(ag.PendingResume) > 0 {
		return skipped(id, "its wait has been answered and the answer is not taken yet; try again once it has moved on"), nil
	}
	if ag.Suspension == nil || ag.RunID == "" {
		return skipped(id, "it is not stopped at a call"), nil
	}
	return e.planMigration(ctx, ag, to)
}

// planMigration is the dry run of one waiting instance against the code of to.
func (e *Engine) planMigration(ctx context.Context, ag Agent, to Definition) (MigrationResult, error) {
	res := MigrationResult{InstanceID: ag.ID, Version: ag.Version}
	open := ag.Suspension

	run, err := e.store.RunSteps(ctx, ag.ID, ag.RunID)
	if err != nil {
		return res, err
	}
	steps, why := dryRunSteps(run, open, e.opts.Redactor.Apply(wrapWorkflow(to.Code)))
	if why != "" {
		return skipped(ag.ID, why), nil
	}

	calls := sandbox.NewMemoryCallCache()
	recorded, err := e.store.Calls().ForScript(ctx, ag.ID, open.Call.Seq)
	if err != nil {
		return res, err
	}
	for idx, rec := range recorded {
		if err := calls.Put(ctx, sandbox.CallKey{Session: ag.ID, Seq: open.Call.Seq, Index: idx}, rec); err != nil {
			return res, err
		}
	}

	sess, err := e.store.Get(ctx, ag.ID)
	if err != nil {
		return res, err
	}
	sessions := agentloopmem.NewSessionStore(nil)
	sess.ID = ag.ID
	sessions.Put(sess)
	overlay := newOverlayStepStore()
	overlay.seed(ag.ID, steps)

	dr := &dryRun{code: to.Code, open: open, calls: calls, sites: map[int]sandbox.Pos{}, seen: map[int]string{}}
	simState, err := sandbox.NewSimState(nil)
	if err != nil {
		return res, err
	}
	// The options the real loop is built from, less the tracer: a proof is no
	// run, and spans for it would read as one.
	opts := e.opts
	opts.TracerProvider = nil
	l := buildLoop(&opts, ag, to, loopEnv{
		client:   refusingLLM{},
		sessions: sessions,
		steps:    overlay,
		calls:    calls,
		// What was granted is honoured, so a call a grant lets through is not
		// asked again; a grant the replay would make is kept in memory.
		grants:  readOnlyGrants{inner: e.store.Grants(), mem: sandbox.NewMemoryGrants()},
		history: e.store,
		rules:   e.tenantRules(ag),
		stage:   &effectStage{},
		// Every handler is cut off, the packs' included: a call the cache does
		// not answer is a divergence, never something to run to find out. What
		// stays real is what stays inside the sandbox (sleep and ask raise
		// the wait the proof is looking for).
		simulation: &sandbox.Simulation{State: simState, Real: simReal},
		wrapPolicy: dr.wrapPolicy,
	})

	ctx, cancel := context.WithTimeout(ctx, e.phaseTimeout(to))
	defer cancel()
	out, runErr := l.Step(ctx, agentloop.StepRequest{SessionID: ag.ID, Scope: agentloop.Scope{WorkspaceID: ag.TenantID}})
	if out.Outcome == agentloop.OutcomeContinue && runErr != nil && ctx.Err() == nil {
		// The overlay or the sandbox builder failed, which says nothing about
		// the script.
		return res, fmt.Errorf("workflow: dry run of %s: %w", ag.ID, runErr)
	}
	dr.judge(&res, e, out, runErr, ctx.Err())
	return res, nil
}

// dryRunSteps is the instance's current run as the proof replays it: the same
// steps and Seqs, without the suspend step the instance is stopped at (a
// script step with no suspension after it is a script to run) and with the new
// script in the places the loop reads the script from. why is not empty when
// the log is not one the proof understands.
func dryRunSteps(run []agentloop.RunStep, open *sandbox.Suspension, script string) (steps []agentloop.RunStep, why string) {
	if len(run) == 0 {
		return nil, "its run has no steps"
	}
	last := run[len(run)-1]
	var args struct {
		Script     int64              `json:"script"`
		Suspension sandbox.Suspension `json:"suspension"`
	}
	if last.StepType != agentloop.StepTypeSuspend || json.Unmarshal(last.ToolArgs, &args) != nil ||
		args.Script != open.Call.Seq || args.Suspension.Call != open.Call {
		return nil, "the end of its log is not the wait it reports; try again in a moment"
	}
	hasUser, hasScript := false, false
	for _, s := range run[:len(run)-1] {
		switch {
		case s.StepType == "user" && !hasUser:
			hasUser = true
			var m map[string]any
			if json.Unmarshal(s.ToolArgs, &m) != nil || m["kind"] != "program" {
				return nil, "its run was not started with a script of the definition"
			}
			m["script"] = script
			b, err := json.Marshal(m)
			if err != nil {
				return nil, "its first step cannot be read"
			}
			s.ToolArgs = b
		case s.StepType == "execute_js" && s.Seq == open.Call.Seq:
			hasScript = true
			s.Content = script
		}
		steps = append(steps, s)
	}
	if !hasUser || !hasScript {
		return nil, "its log does not hold the script it waits in"
	}
	return steps, ""
}

// dryRun watches the calls the new code makes, before the policy sees them
// and so before the replay cache answers or refuses: the cache only refuses a
// changed call for functions that must not run twice, and for the others lets
// the handler run, which a proof would never notice.
type dryRun struct {
	code  string
	open  *sandbox.Suspension
	calls sandbox.CallCache

	mu    sync.Mutex
	div   *Divergence
	sites map[int]sandbox.Pos
	// seen holds the calls the script reached, by index, with their name.
	seen map[int]string
}

func (d *dryRun) wrapPolicy(inner sandbox.Policy) sandbox.Policy {
	return sandbox.PolicyFunc(func(ctx context.Context, c sandbox.Call) sandbox.Decision {
		d.observe(ctx, c)
		return inner.Decide(ctx, c)
	})
}

func (d *dryRun) observe(ctx context.Context, c sandbox.Call) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.seen[c.Index] = c.Name
	if len(c.Sites) > 0 {
		d.sites[c.Index] = c.Sites[0]
	}
	if d.div != nil {
		return
	}
	was, ok := d.expected(ctx, c)
	if ok {
		return
	}
	d.div = &Divergence{Index: c.Index, Was: was, Now: c.Name}
	d.div.Line, d.div.Col = d.position(c.Index)
}

// expected says whether the call is the one the recorded run made at its
// index, and what that was when it is not.
func (d *dryRun) expected(ctx context.Context, c sandbox.Call) (was string, ok bool) {
	switch {
	case c.Index == d.open.Call.Index:
		// The call the instance waits in never completed, so nothing is
		// recorded for it; it must be the same function, and the payload of
		// the wait is compared once the script has stopped.
		return d.open.Call.Name, c.Name == d.open.Call.Name
	case c.Index > d.open.Call.Index:
		return "(the script waited here)", false
	}
	rec, found, err := d.calls.Get(ctx, sandbox.CallKey{Session: c.Session.ID, Seq: c.Session.Seq, Index: c.Index})
	switch {
	case err != nil || !found:
		// A Sensitive call that only reads is never recorded, so a replay
		// would run it again; the proof cannot know what it would do.
		if c.Sensitive && c.Class != sandbox.Write && c.Class != sandbox.Irreversible {
			return "(a sensitive call, whose result is not recorded)", false
		}
		return "(no call recorded)", false
	case rec.Answers(c):
		return rec.Name, true
	case rec.Name == c.Name:
		return rec.Name + " with other arguments", false
	}
	return rec.Name, false
}

func (d *dryRun) position(index int) (line, col int) {
	p, ok := d.sites[index]
	if !ok {
		return 0, 0
	}
	if sites := AuthorSites(d.code, [][2]int{{p.Line, p.Col}}); len(sites) > 0 {
		return sites[0][0], sites[0][1]
	}
	return 0, 0
}

// judge turns what the dry run did into the plan's verdict.
func (d *dryRun) judge(res *MigrationResult, e *Engine, out agentloop.StepResult, runErr, ctxErr error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	diverge := func(div Divergence, format string, args ...any) {
		res.Outcome, res.Reason, res.At = MigrationDivergent, fmt.Sprintf(format, args...), &div
	}
	open := d.open.Call
	if d.div != nil {
		div := *d.div
		diverge(div, "call #%d was %s and the new code makes %s there, so the calls the instance already made no longer match",
			div.Index, div.Was, div.Now)
		return
	}
	switch {
	case out.Outcome == agentloop.OutcomeSuspended && out.Suspend != nil:
	case ctxErr != nil:
		diverge(Divergence{Index: open.Index, Was: open.Name, Now: "(no answer in time)"},
			"the new code did not reach a wait in time: %v", ctxErr)
		return
	case out.Outcome == agentloop.OutcomeAnswered:
		diverge(Divergence{Index: open.Index, Was: open.Name, Now: "(the end of the script)"},
			"the new code finishes before it reaches the wait the instance is stopped at (call #%d, %s)", open.Index, open.Name)
		return
	default:
		msg := "it stopped"
		if runErr != nil {
			msg = e.opts.Redactor.Apply(runErr.Error())
		}
		diverge(Divergence{Index: open.Index, Was: open.Name, Now: "(an error)"},
			"the new code fails before it reaches the wait the instance is stopped at: %s", msg)
		return
	}

	if was, is, same := sameSuspension(d.open, e.redactedSuspension(out.Suspend)); !same {
		div := Divergence{Index: out.Suspend.Call.Index, Was: was, Now: is}
		div.Line, div.Col = d.position(div.Index)
		diverge(div, "the new code waits differently: it was %s and is %s", was, is)
		return
	}
	// A call that never reached the policy (its arguments were refused before
	// it was made) left a hole the script may have stepped over.
	holes := make([]int, 0)
	for i := 0; i < open.Index; i++ {
		if _, ok := d.seen[i]; !ok {
			holes = append(holes, i)
		}
	}
	if len(holes) > 0 {
		sort.Ints(holes)
		diverge(Divergence{Index: holes[0], Was: "(a recorded call)", Now: "(no call: its arguments were refused)"},
			"the new code never made call #%d: its arguments were refused before the call", holes[0])
		return
	}
	res.Outcome = MigrationMigratable
	res.Reason = fmt.Sprintf("the %d calls before the wait are answered from the record and the new code waits in %s at call #%d as the instance does",
		open.Index, open.Name, open.Index)
}

// sameSuspension compares the wait the new code stopped at with the one the
// instance is stopped at, and describes both. Payloads are compared as
// values, not as bytes; a sleep's wake-up time is the one field that is
// different on every run, so only its duration counts.
func sameSuspension(old, now *sandbox.Suspension) (wasText, nowText string, same bool) {
	wasText, nowText = describeWait(old), describeWait(now)
	if old.Reason != now.Reason || old.Call != now.Call {
		return wasText, nowText, false
	}
	if old.Reason == sandbox.SuspendSleep {
		var a, b sandbox.SleepPayload
		if json.Unmarshal(old.Payload, &a) != nil || json.Unmarshal(now.Payload, &b) != nil {
			return wasText, nowText, false
		}
		return wasText, nowText, a.Ms == b.Ms
	}
	var a, b any
	if json.Unmarshal(old.Payload, &a) != nil || json.Unmarshal(now.Payload, &b) != nil {
		return wasText, nowText, false
	}
	return wasText, nowText, reflect.DeepEqual(a, b)
}

// describeWait says what a call waits for in the words a person reading the
// plan would use, because the plan's whole point is to show the difference
// between two of them.
func describeWait(s *sandbox.Suspension) string {
	text := string(s.Payload)
	switch s.Reason {
	case sandbox.SuspendSleep:
		var p sandbox.SleepPayload
		if json.Unmarshal(s.Payload, &p) == nil {
			text = fmt.Sprintf("sleep for %dms", p.Ms)
		}
	case sandbox.SuspendApproval:
		var p workflowApprovalPayload
		if json.Unmarshal(s.Payload, &p) == nil {
			text = fmt.Sprintf("approval %s: %s", p.Func, p.Question)
		}
	case sandbox.SuspendEvent:
		var p waitPayload
		if json.Unmarshal(s.Payload, &p) == nil && p.Mode == waitModeSignal {
			text = fmt.Sprintf("signal %q", p.Signal)
			if p.TimeoutMs > 0 {
				text += fmt.Sprintf(" with a timeout of %dms", p.TimeoutMs)
			}
		}
	}
	if len(text) > 300 {
		text = text[:300] + "..."
	}
	return fmt.Sprintf("call #%d %s: %s", s.Call.Index, s.Call.Name, text)
}

// readOnlyGrants answers from what was granted and keeps what the replay
// grants to itself: a proof must not leave an approval behind.
type readOnlyGrants struct{ inner, mem sandbox.GrantStore }

func (g readOnlyGrants) Granted(ctx context.Context, k sandbox.GrantKey) (bool, error) {
	if ok, err := g.mem.Granted(ctx, k); ok || err != nil {
		return ok, err
	}
	return g.inner.Granted(ctx, k)
}

func (g readOnlyGrants) Grant(ctx context.Context, k sandbox.GrantKey, label string) error {
	return g.mem.Grant(ctx, k, label)
}

// refusingLLM is the model of a proof: a script is run, never asked for, so a
// call to it is a bug and says so.
type refusingLLM struct{}

var errNoModel = errors.New("workflow: a migration's dry run does not call the model")

func (refusingLLM) Name() string { return "migration-dry-run" }
func (refusingLLM) Complete(context.Context, llm.CompletionRequest) (llm.CompletionResponse, error) {
	return llm.CompletionResponse{}, errNoModel
}
func (refusingLLM) Stream(context.Context, llm.CompletionRequest, func(string)) (llm.CompletionResponse, error) {
	return llm.CompletionResponse{}, errNoModel
}

// overlayStepStore is the log a dry run reads and writes: a copy of the
// instance's steps that keeps their real Seqs, because a suspended script is
// named by the Seq of its step and the call cache is keyed by it. What the run
// appends lands after the copy and goes nowhere else.
type overlayStepStore struct {
	mu   sync.Mutex
	rows map[string][]agentloop.RunStep
}

var _ agentloop.StepStore = (*overlayStepStore)(nil)

func newOverlayStepStore() *overlayStepStore {
	return &overlayStepStore{rows: map[string][]agentloop.RunStep{}}
}

func copyStep(s agentloop.RunStep) agentloop.RunStep {
	s.ToolArgs = append(json.RawMessage(nil), s.ToolArgs...)
	return s
}

// seed replaces a session's rows with copies of steps, ordered by Seq.
func (o *overlayStepStore) seed(session string, steps []agentloop.RunStep) {
	rows := make([]agentloop.RunStep, len(steps))
	for i, s := range steps {
		rows[i] = copyStep(s)
		rows[i].SessionID = session
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Seq < rows[j].Seq })
	o.mu.Lock()
	o.rows[session] = rows
	o.mu.Unlock()
}

// Append numbers the step one past the highest Seq of its session, whatever
// Seq it came with.
func (o *overlayStepStore) Append(_ context.Context, step agentloop.RunStep) (int64, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	rows := o.rows[step.SessionID]
	step = copyStep(step)
	step.Seq = 1
	if n := len(rows); n > 0 {
		step.Seq = rows[n-1].Seq + 1
	}
	o.rows[step.SessionID] = append(rows, step)
	return step.Seq, nil
}

// LastN returns the newest n rows of a session, oldest first; n <= 0 is all.
func (o *overlayStepStore) LastN(_ context.Context, session string, n int) ([]agentloop.RunStep, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	rows := o.rows[session]
	if n > 0 && len(rows) > n {
		rows = rows[len(rows)-n:]
	}
	out := make([]agentloop.RunStep, len(rows))
	for i, s := range rows {
		out[i] = copyStep(s)
	}
	return out, nil
}
