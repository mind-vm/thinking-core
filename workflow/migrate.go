package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"sync"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentloopmem"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/pgstore"
	"github.com/mind-vm/thinking-core/workflow/scenario"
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
	// DryRun makes MigrateInstances stop at the plan. PlanMigration never
	// writes, so it plans the same either way.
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

// Divergence is shared with replay, which reports the same first-difference
// shape; the alias keeps the migration JSON and the Go name unchanged.
type Divergence = scenario.Divergence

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

	// replay is what the proof saw the new code do, kept for the apply: where
	// each call and each when() before the wait sits in the new code, which
	// is what the instance's diagram state is re-placed by. It is the proof's
	// own observation, not a second computation, so it cannot disagree with it.
	replay *migrationReplay
}

// migrationReplay is the part of a proof the apply writes down.
type migrationReplay struct {
	// calls are the sites of each call index in the new code's coordinates.
	calls map[int][][2]int
	// branches are the when() outcomes the replay evaluated, in the new
	// code's coordinates.
	branches []scenario.BranchEntry
}

// PlanMigration runs the dry run for every instance the spec names. A problem
// with one instance is its result; an error is for a request that cannot be
// answered at all (an unknown version, a database that does not respond).
func (e *Engine) PlanMigration(ctx context.Context, tenant string, spec MigrationSpec) ([]MigrationResult, error) {
	out, _, err := e.planFor(ctx, tenant, spec)
	return out, err
}

// planFor is PlanMigration, and the definition it plans for: the apply needs it
// again and must not read it a second time, as a second read could be of
// something else.
func (e *Engine) planFor(ctx context.Context, tenant string, spec MigrationSpec) ([]MigrationResult, Definition, error) {
	if spec.Definition == "" || spec.From <= 0 || spec.To <= 0 || spec.From == spec.To {
		return nil, Definition{}, fmt.Errorf("%w: a migration names a definition and two different versions of it", ErrInvalid)
	}
	if len(spec.Instances) > maxMigrationInstances {
		return nil, Definition{}, fmt.Errorf("%w: %d instances is more than one migration takes (%d); send them in parts", ErrInvalid, len(spec.Instances), maxMigrationInstances)
	}
	from, err := loadDefinition(ctx, e.pool, tenant, spec.Definition, spec.From)
	if err != nil {
		return nil, Definition{}, err
	}
	to, err := loadDefinition(ctx, e.pool, tenant, spec.Definition, spec.To)
	if err != nil {
		return nil, Definition{}, err
	}
	if from.Kind != KindWorkflow || to.Kind != KindWorkflow {
		return nil, Definition{}, fmt.Errorf("%w: only a workflow's waiting instances can be migrated; an agent's script is whatever its model wrote", ErrInvalid)
	}

	// A list that names an instance twice would apply it twice: the second
	// time it is skipped ("runs version N"), which reads as a failure.
	ids := dedupeIDs(spec.Instances)
	if len(ids) == 0 {
		if ids, err = e.liveInstances(ctx, tenant, spec.Definition, spec.From); err != nil {
			return nil, Definition{}, err
		}
	}
	out := make([]MigrationResult, 0, len(ids))
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, Definition{}, err
		}
		res, err := e.planOne(ctx, tenant, id, spec, to)
		if err != nil {
			return nil, Definition{}, err
		}
		out = append(out, res)
	}
	return out, to, nil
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

func dedupeIDs(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func skipped(id, why string) MigrationResult {
	return MigrationResult{InstanceID: id, Outcome: MigrationSkipped, Reason: why}
}

// planOne decides whether an instance can be judged at all, and judges it.
func (e *Engine) planOne(ctx context.Context, tenant, id string, spec MigrationSpec, to Definition) (MigrationResult, error) {
	if notFoundIfNotUUID(tenant, id) != nil {
		return skipped(id, "no such instance"), nil
	}
	ag, err := loadAgent(ctx, e.pool, id)
	if errors.Is(err, ErrNotFound) || (err == nil && ag.TenantID != tenant) {
		// Another tenant's instance looks the same as none.
		return skipped(id, "no such instance"), nil
	}
	if err != nil {
		return MigrationResult{}, err
	}
	if res := judgeable(ag, spec, to); res != nil {
		return *res, nil
	}
	return e.planMigration(ctx, e.pool, ag, to)
}

// judgeable says why an instance cannot be judged at all, or nil. The apply
// asks it again of the instance it holds the lock on: the plan's answer is
// about a row that may have moved.
func judgeable(ag Agent, spec MigrationSpec, to Definition) *MigrationResult {
	skip := func(why string) *MigrationResult { r := skipped(ag.ID, why); return &r }
	switch {
	case ag.DefinitionID != spec.Definition:
		return skip(fmt.Sprintf("it is an instance of %s, not %s", ag.DefinitionID, spec.Definition))
	case ag.DefinitionVersion != spec.From:
		return skip(fmt.Sprintf("it runs version %d, not %d", ag.DefinitionVersion, spec.From))
	case to.RetiredAt != nil:
		return skip(fmt.Sprintf("version %d was killed and takes no more instances", spec.To))
	}
	switch ag.Status {
	case StatusCompleted, StatusFailed, StatusKilled:
		return skip("it has ended")
	case StatusCreated, StatusRunning:
		return skip("it is running: a script that is running is not stopped at a wait to compare; try again once it waits")
	}
	if len(ag.PendingResume) > 0 {
		return skip("its wait has been answered and the answer is not taken yet; try again once it has moved on")
	}
	if ag.Suspension == nil || ag.RunID == "" {
		return skip("it is not stopped at a call")
	}
	return nil
}

// storedScript is the text a run keeps of its script: the wrapped code, redacted
// as every stored step is. The proof runs it and the apply stores it, so the
// two cannot differ.
func (e *Engine) storedScript(lang Language, to Definition) string {
	return e.opts.Redactor.Apply(lang.Program(to.Code))
}

// planMigration is the dry run of one waiting instance against the code of to.
// Every read it makes goes through q: the apply passes the transaction that
// holds the instance's row lock, because a read through the pool needs a second
// connection, and with the pool full of writers queued on that lock nobody
// ever gets one.
func (e *Engine) planMigration(ctx context.Context, q pgstore.Querier, ag Agent, to Definition) (MigrationResult, error) {
	store := e.store.On(q)
	res := MigrationResult{InstanceID: ag.ID, Version: ag.Version}
	open := ag.Suspension
	from, err := loadDefinition(ctx, q, ag.TenantID, ag.DefinitionID, ag.DefinitionVersion)
	if err != nil {
		return res, err
	}
	if from.Language != to.Language {
		return skipped(ag.ID, fmt.Sprintf("version %d is written in another language; it ends on version %d", to.Version, from.Version)), nil
	}
	lang, err := languageOf(&e.opts, to)
	if err != nil {
		return res, invalidf("definition %s: %v", to.ID, err)
	}

	run, err := store.RunSteps(ctx, ag.ID, ag.RunID)
	if err != nil {
		return res, err
	}
	steps, why := dryRunSteps(run, open, e.storedScript(lang, to))
	if why != "" {
		return skipped(ag.ID, why), nil
	}

	calls := sandbox.NewMemoryCallCache()
	recorded, err := store.Calls().ForScript(ctx, ag.ID, open.Call.Seq)
	if err != nil {
		return res, err
	}
	for idx, rec := range recorded {
		if err := calls.Put(ctx, sandbox.CallKey{Session: ag.ID, Seq: open.Call.Seq, Index: idx}, rec); err != nil {
			return res, err
		}
	}

	sess, err := store.Get(ctx, ag.ID)
	if err != nil {
		return res, err
	}
	sessions := agentloopmem.NewSessionStore(nil)
	sess.ID = ag.ID
	sessions.Put(sess)
	overlay := newOverlayStepStore()
	overlay.seed(ag.ID, steps)

	old, err := oldCallAccounts(ctx, q, ag.ID, open.Call.Seq)
	if err != nil {
		return res, err
	}
	stage := &effectStage{}
	dr := &dryRun{
		stage: stage,
		code:  to.Code, open: open, recorded: recorded, old: old,
		seen: map[int]dryCall{}, evs: map[int]dryEvent{},
	}
	// The options the real loop is built from, less the tracer: a proof is no
	// run, and spans for it would read as one.
	opts := e.opts
	opts.TracerProvider = nil
	l := buildLoop(&opts, ag, to, loopEnv{
		scripts:  lang.Scripts(),
		client:   refusingLLM{},
		sessions: sessions,
		steps:    overlay,
		calls:    calls,
		// What was granted is honoured, so a call a grant lets through is not
		// asked again; a grant the replay would make is kept in memory.
		grants:  readOnlyGrants{inner: store.Grants(), mem: sandbox.NewMemoryGrants()},
		history: store,
		rules:   tenantRulesOn(q, ag),
		stage:   stage,
		// What a Validate reads must be what production's reads, or a call
		// the new definition would refuse (an agent version that was killed
		// since) passes the proof and fails the instance after the apply. All
		// three are reads.
		children: func(ctx context.Context, parent string, seq int64) (int, error) {
			return countChildrenOn(ctx, q, parent, seq)
		},
		childOpen: func(ctx context.Context, name string, version int) error {
			return agentVersionOpenOn(ctx, q, ag.TenantID, name, version)
		},
		keyHolder: func(ctx context.Context, key string) (string, error) {
			return otherKeyHolderOn(ctx, q, ag, key)
		},
		// No sandbox.Simulation: a simulated gate hands Validate an empty
		// SimState, and a pack whose Validate reads the host (a file, a
		// command on the PATH) would see another world than production does.
		// Instead the observer answers every call the record does not, so no
		// handler of a pack runs and Validate still reads as it does for real.
		observer:   dryObserver{d: dr},
		wrapPolicy: dr.wrapPolicy,
	})

	ctx, cancel := context.WithTimeout(ctx, e.phaseTimeout(to))
	defer cancel()
	out, runErr := l.Step(ctx, agentloop.StepRequest{SessionID: ag.ID, Scope: agentloop.Scope{WorkspaceID: ag.TenantID}, OnEvent: dr.onEvent})
	if out.Outcome == agentloop.OutcomeContinue && runErr != nil && ctx.Err() == nil {
		// The overlay or the sandbox builder failed, which says nothing about
		// the script.
		return res, fmt.Errorf("workflow: dry run of %s: %w", ag.ID, runErr)
	}
	dr.judge(&res, e, out, runErr, ctx.Err())
	if res.Outcome == MigrationMigratable {
		if div, reason := webhookSignalDropped(from, to, open); div != nil {
			res.Outcome, res.Reason, res.At, res.replay = MigrationDivergent, reason, div, nil
		}
	}
	return res, nil
}

// webhookSignalDropped is a divergence when the instance waits for a signal
// that a third party may send through the incoming webhook under the old
// version and may not under the new one: the sender would be refused (403)
// while the instance waits for exactly that message, and the proof, which only
// looks at the script, would never say so.
func webhookSignalDropped(from, to Definition, open *sandbox.Suspension) (*Divergence, string) {
	if open.Reason != sandbox.SuspendEvent {
		return nil, ""
	}
	var p waitPayload
	if json.Unmarshal(open.Payload, &p) != nil || p.Mode != waitModeSignal {
		return nil, ""
	}
	accepts := func(d Definition) bool {
		return d.Triggers.Webhook != nil && slices.Contains(d.Triggers.Webhook.Signals, p.Signal)
	}
	if !accepts(from) || accepts(to) {
		return nil, ""
	}
	return &Divergence{
			Index: open.Call.Index,
			Was:   fmt.Sprintf("signal %q accepted by the incoming webhook", p.Signal),
			Now:   "(not accepted by the incoming webhook)",
		},
		fmt.Sprintf("version %d no longer accepts the signal %q by webhook (triggers.webhook.signals), which this instance is waiting for; add it to the new version's triggers or send it another way", to.Version, p.Signal)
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
			// Raw values, so that whatever else the step holds is written back
			// as it was and not as a float64 would print it.
			var m map[string]json.RawMessage
			var kind string
			if json.Unmarshal(s.ToolArgs, &m) != nil || json.Unmarshal(m["kind"], &kind) != nil || kind != "program" {
				return nil, "its run was not started with a script of the definition"
			}
			sb, err := json.Marshal(script)
			if err != nil {
				return nil, "its first step cannot be read"
			}
			m["script"] = sb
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

// dryRun collects what the new code does, call by call, from three sides: the
// policy (which sees the call and its arguments before anything answers it),
// the observer (which is asked only when the record does not answer) and the
// call events (which say what the script was finally given). A call counts as
// matched only when the record was delivered to the script: a policy that
// would now refuse it, a result over a new cap or a changed Validate each make
// the script see an error where it saw an answer, and a script that catches
// the error then does something else, possibly the side effect again.
type dryRun struct {
	stage    *effectStage
	code     string
	open     *sandbox.Suspension
	recorded map[int]sandbox.CallRecord
	// old is the first run's account of each call (the call events), by index.
	old map[int]oldCall

	mu   sync.Mutex
	seen map[int]dryCall
	evs  map[int]dryEvent
}

// oldCall is what the feed says the instance's own run did at an index.
type oldCall struct{ name, verdict string }

type dryCall struct {
	name string
	// answers: the record at this index is the account of this very call.
	answers   bool
	sensitive bool
	// marked is a Sensitive Write or Irreversible call, the only sensitive
	// kind that leaves a row.
	marked bool
}

type dryEvent struct {
	name, verdict, err string
	cached             bool
	line, col          int
	sites              [][2]int
}

// oldCallAccounts reads the call events of one script run. A call that
// suspended and was then answered has two; the later one is the account.
func oldCallAccounts(ctx context.Context, q pgstore.Querier, agentID string, seq int64) (map[int]oldCall, error) {
	rows, err := q.Query(ctx,
		`SELECT (payload->>'index')::int, coalesce(payload->>'name', ''), coalesce(payload->>'verdict', '')
		 FROM events WHERE agent_id = $1 AND type = 'call' AND (payload->>'seq')::bigint = $2 ORDER BY id`, agentID, seq)
	if err != nil {
		return nil, fmt.Errorf("workflow: read call events of %s: %w", agentID, err)
	}
	defer rows.Close()
	out := map[int]oldCall{}
	for rows.Next() {
		var (
			idx int
			c   oldCall
		)
		if err := rows.Scan(&idx, &c.name, &c.verdict); err != nil {
			return nil, err
		}
		out[idx] = c
	}
	return out, rows.Err()
}

func (d *dryRun) wrapPolicy(inner sandbox.Policy) sandbox.Policy {
	return sandbox.PolicyFunc(func(ctx context.Context, c sandbox.Call) sandbox.Decision {
		rec, found := d.recorded[c.Index]
		d.mu.Lock()
		d.seen[c.Index] = dryCall{name: c.Name, answers: found && rec.Answers(c), sensitive: c.Sensitive, marked: c.Sensitive && (c.Class == sandbox.Write || c.Class == sandbox.Irreversible)}
		d.mu.Unlock()
		return inner.Decide(ctx, c)
	})
}

// onEvent keeps the gate's call events: the one account of what each call
// ended as, errors from the result cap and from Validate included.
func (d *dryRun) onEvent(ev agentloop.RunEvent) {
	if ev.Type != "sandbox_event" || ev.Args["kind"] != string(sandbox.EventCall) {
		return
	}
	p, _ := ev.Args["payload"].(map[string]any)
	if p == nil {
		return
	}
	c := dryEvent{
		name: asString(p["name"]), verdict: asString(p["verdict"]), err: asString(p["error"]),
		line: int(asInt64(p["line"])), col: int(asInt64(p["col"])), sites: asSites(p["sites"]),
	}
	c.cached, _ = p["cached"].(bool)
	d.mu.Lock()
	d.evs[int(asInt64(p["index"]))] = c
	d.mu.Unlock()
}

// dryObserver is asked after the replay cache, so only for a call the record
// does not answer. It refuses all of them: nothing the record cannot vouch for
// is run to find out what it does. The one exception is the call the instance
// waits in, because reaching it and raising its wait is what the proof is
// for, and only for the functions whose handler does nothing but raise it.
type dryObserver struct{ d *dryRun }

// waitCalls are the functions whose handlers only wait. A pack's own function
// that waits from inside its handler may have done something first, so it is
// not on the list and its wait cannot be proven.
var waitCalls = map[string]bool{"wf.wait": true, "wf.signal": true, wfReview: true, "sleep": true, "ask": true}

func (o dryObserver) Before(_ context.Context, c sandbox.Call) (any, bool, error) {
	if c.Index == o.d.open.Call.Index && c.Name == o.d.open.Call.Name && waitCalls[c.Name] {
		return nil, false, nil
	}
	return nil, false, errors.New("the migration check does not run calls the instance's record does not answer")
}

func (dryObserver) After(context.Context, sandbox.Call, any, error) error { return nil }

func isRefusal(verdict string) bool {
	switch verdict {
	case "invalid", "deny", "declined", "refused":
		return true
	}
	return false
}

func (d *dryRun) position(line, col int) (int, int) {
	if line == 0 {
		return 0, 0
	}
	if sites := AuthorSites(d.code, [][2]int{{line, col}}); len(sites) > 0 {
		return sites[0][0], sites[0][1]
	}
	return 0, 0
}

// check says whether the script was given at index i what the instance was
// given there, and if not, how it differs.
func (d *dryRun) check(i int, ev dryEvent) (div *Divergence, reason string) {
	div, reason, _ = judgeCall(i, d.seen[i], ev, d.recorded, d.old, true)
	if div != nil {
		div.Line, div.Col = d.position(ev.line, ev.col)
	}
	return div, reason
}

// Notes judgeCall adds to a call that matched, for a replay to report.
const (
	// noteLimited: a marked Sensitive Write matched by name only, because its
	// arguments are never stored.
	noteLimited = "limited"
	// noteUnrecorded: a Sensitive call that leaves no row, so the record can
	// neither confirm nor deny it.
	noteUnrecorded = "unrecorded"
)

// judgeCall is the one verdict on a call, shared by the migration's proof and
// by replay so that "the same call as the record's" cannot mean two things.
// strictSensitive is what separates them: a migration cannot prove a
// sensitive call and says so, while a replay of an ended instance has nothing
// to protect by refusing, and reports what it could not check instead. The
// divergence has no Line or Col; they are positions in the caller's code.
func judgeCall(i int, s dryCall, ev dryEvent, recorded map[int]sandbox.CallRecord, olds map[int]oldCall, strictSensitive bool) (div *Divergence, reason, note string) {
	rec, found := recorded[i]
	at := func(was, now string) *Divergence { return &Divergence{Index: i, Was: was, Now: now} }
	if s.sensitive && strictSensitive {
		// A sensitive call's arguments are not stored (only that it ran), so
		// a changed amount is as recorded as the same one.
		return at(ev.name+" (marked)", ev.name), fmt.Sprintf("cannot be proven: %s is marked and stores no arguments, so the record cannot tell the call the instance made from the one the new code makes", ev.name), ""
	}
	if found {
		switch {
		case rec.Name != ev.name:
			return at(rec.Name, ev.name), fmt.Sprintf("call #%d was %s and the new code makes %s there, so the calls the instance already made no longer match", i, rec.Name, ev.name), ""
		case s.name == "" || (s.answers && !ev.cached):
			// Refused before the policy (Validate) or after it (the policy,
			// approval, a cap): the script is given an error where the
			// instance was given an answer.
			return at(rec.Name+" (answered)", fmt.Sprintf("%s (%s: %s)", ev.name, ev.verdict, ev.err)),
				fmt.Sprintf("the new definition would not let call #%d through (%s: %s); the script would get an error where the instance got an answer", i, ev.verdict, ev.err), ""
		case !s.answers:
			return at(rec.Name+" with other arguments", ev.name), fmt.Sprintf("call #%d is %s with other arguments than the instance made it with", i, ev.name), ""
		case ev.err != rec.Err && ev.err != ev.name+": "+rec.Err:
			// Production stores the handler's raw error, and a simulated answer
			// reaches the script with the function's name in front (the gate adds
			// it to every error a Simulator returns). Same failure, so not a
			// difference; the script does read the prefixed text, a known limit
			// of answering from the record without a core change.
			return at(rec.Name+" (answered)", fmt.Sprintf("%s (%s)", ev.name, ev.err)),
				fmt.Sprintf("the recorded answer of call #%d does not reach the script under the new definition (%s)", i, ev.err), ""
		}
		if s.marked {
			return nil, "", noteLimited
		}
		return nil, "", ""
	}
	// No record: fine only for a call that was refused then and is refused the
	// same way now (a declined approval, a call its Validate rejected), because
	// refusing again is what the instance saw.
	old, has := olds[i]
	if has && old.name == ev.name && isRefusal(old.verdict) && ev.verdict == old.verdict && !ev.cached {
		return nil, "", ""
	}
	if s.sensitive && !s.marked && has && old.name == ev.name && !isRefusal(old.verdict) && !isRefusal(ev.verdict) {
		// A Sensitive read or external call is never stored, so a missing row
		// is what a faithful run looks like, but only where the events say the
		// instance made this very call and was not refused: absence of a row
		// must not hide a different call, an extra one, or a refusal.
		// The scenario or the pack answers it.
		return nil, "", noteUnrecorded
	}
	was := "(no call recorded)"
	if has {
		was = fmt.Sprintf("%s (%s)", old.name, old.verdict)
	}
	return at(was, fmt.Sprintf("%s (%s)", ev.name, ev.verdict)),
		fmt.Sprintf("call #%d has no record to answer it and is not a refusal the instance saw", i), ""
}

// judge turns what the dry run did into the plan's verdict.
func (d *dryRun) judge(res *MigrationResult, e *Engine, out agentloop.StepResult, runErr, ctxErr error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	diverge := func(div Divergence, reason string) {
		res.Outcome, res.Reason, res.At = MigrationDivergent, reason, &div
	}
	open := d.open.Call
	suspended := out.Outcome == agentloop.OutcomeSuspended && out.Suspend != nil

	for i := 0; i < open.Index; i++ {
		ev, ok := d.evs[i]
		if !ok {
			if suspended {
				// The new code stepped over a call without making it.
				diverge(Divergence{Index: i, Was: "(a recorded call)", Now: "(no call)"},
					fmt.Sprintf("the new code never made call #%d", i))
				return
			}
			break
		}
		if div, reason := d.check(i, ev); div != nil {
			diverge(*div, reason)
			return
		}
	}
	if ev, ok := d.evs[open.Index]; ok && ev.name != open.Name {
		div := Divergence{Index: open.Index, Was: open.Name, Now: ev.name}
		div.Line, div.Col = d.position(ev.line, ev.col)
		diverge(div, fmt.Sprintf("call #%d was %s, where the instance waits, and the new code makes %s there", open.Index, open.Name, ev.name))
		return
	}
	for i, ev := range d.evs {
		if i > open.Index {
			div := Divergence{Index: i, Was: "(the script waited before this)", Now: ev.name}
			div.Line, div.Col = d.position(ev.line, ev.col)
			diverge(div, fmt.Sprintf("the new code goes on to call #%d (%s) past the call the instance waits in", i, ev.name))
			return
		}
	}

	switch {
	case suspended:
	case ctxErr != nil:
		diverge(Divergence{Index: open.Index, Was: open.Name, Now: "(no answer in time)"},
			fmt.Sprintf("the new code did not reach a wait in time: %v", ctxErr))
		return
	case out.Outcome == agentloop.OutcomeAnswered:
		diverge(Divergence{Index: open.Index, Was: open.Name, Now: "(the end of the script)"},
			fmt.Sprintf("the new code finishes before it reaches the wait the instance is stopped at (call #%d, %s)", open.Index, open.Name))
		return
	default:
		msg := "it stopped"
		if runErr != nil {
			msg = e.opts.Redactor.Apply(runErr.Error())
		}
		diverge(Divergence{Index: open.Index, Was: open.Name, Now: "(an error)"},
			"the new code fails before it reaches the wait the instance is stopped at: "+msg)
		return
	}

	if was, is, same := sameSuspension(d.open, e.redactedSuspension(out.Suspend)); !same {
		div := Divergence{Index: out.Suspend.Call.Index, Was: was, Now: is}
		if ev, ok := d.evs[div.Index]; ok {
			div.Line, div.Col = d.position(ev.line, ev.col)
		}
		diverge(div, fmt.Sprintf("the new code waits differently: it was %s and is %s", was, is))
		return
	}
	res.Outcome = MigrationMigratable
	res.replay = d.replay(open.Index)
	res.Reason = fmt.Sprintf("the %d calls before the wait were delivered from the record and the new code waits in %s at call #%d as the instance does",
		open.Index, open.Name, open.Index)
}

// replay is what the apply needs of a proof that passed: the sites of each
// call up to and including the wait, in the author's coordinates (as the call
// feed writes them), and the when() outcomes the replay evaluated.
func (d *dryRun) replay(upTo int) *migrationReplay {
	r := &migrationReplay{calls: map[int][][2]int{}, branches: d.stage.branchEntries(d.code)}
	for i := 0; i <= upTo; i++ {
		if ev, ok := d.evs[i]; ok {
			if sites := AuthorSites(d.code, ev.sites); len(sites) > 0 {
				r.calls[i] = sites
			}
		}
	}
	return r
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
	case sandbox.SuspendApproval, sandbox.SuspendReview:
		var p workflowApprovalPayload
		if json.Unmarshal(s.Payload, &p) == nil {
			text = fmt.Sprintf("approval %s: %s", p.Func, p.Question)
		}
	case sandbox.SuspendEvent:
		var p waitPayload
		if json.Unmarshal(s.Payload, &p) == nil && p.Mode == waitModeConnection {
			text = fmt.Sprintf("the connection %s to be signed in again", p.Connection)
		} else if p.Mode == waitModeSignal {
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
