package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/pgstore"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// ReplayRole is the role that may start, read, list and delete replays
// (besides the tenant's admin, and the shadow role, which already sees the
// same class of data: real inputs and what real systems answered). It is held
// apart from shadow so a regression principal, a CI job say, can replay
// without the power to read production live or to spend the shadow budget.
// The simulator role never has it: a replay report is production data.
const ReplayRole = "replay"

// MaxReplaySources caps the instances one replay runs. A replay asks no model
// and reads nothing live, so the bound is jobs and not money, which is why it
// is higher than a shadow run's.
const MaxReplaySources = 50

// defaultReplayWindow is how many instances a window takes when it names no
// limit.
const defaultReplayWindow = 20

// ReplayRequest is what StartReplay takes: a scenario with a replay block,
// optionally a draft definition, and which ended instances to replay: by id,
// or the newest in a window. Neither is refused: a replay without a source is
// a simulation.
type ReplayRequest struct {
	Scenario   *scenario.Scenario
	Definition *Definition
	Instances  []string
	Window     *ShadowWindow
}

// ReplayRecord is a replay as the API shows it.
type ReplayRecord struct {
	SimulationRecord
	Sources   int
	ExpiresAt *time.Time
}

// replaySource is one ended instance as it was when the replay was queued. It
// holds no input and no result: a replay compares argument hashes, so the job
// reads the raw start, signals and answers itself, and what is stored here is
// only what identifies the record and what the diff compares against.
type replaySource struct {
	InstanceID string    `json:"instance_id"`
	Version    int       `json:"version"`
	CreatedAt  time.Time `json:"created_at"`
	Origin     string    `json:"origin,omitempty"`
	// Real is what the instance did, redacted, for the diff.
	Real   *scenario.RealSide `json:"real,omitempty"`
	Record replayPointer      `json:"record"`
	// Limited names what the comparison cannot check because the data was
	// redacted where it was stored.
	Limited []string `json:"limited,omitempty"`
}

// replayPointer says which record was meant. The job refuses to run against a
// record whose fingerprint differs: it was not the one the person asked about.
type replayPointer struct {
	Seq         int64  `json:"seq"`
	Calls       int    `json:"calls"`
	Fingerprint string `json:"fingerprint"`
}

func (a Actor) mayReplay() bool {
	return a.Admin || slices.Contains(a.Roles, ReplayRole) || slices.Contains(a.Roles, ShadowRole)
}

func requireReplay(actor Actor) error {
	if !actor.mayReplay() {
		return fmt.Errorf("%w: replays read production data; they need the %q (or %q) role", ErrForbidden, ReplayRole, ShadowRole)
	}
	return nil
}

// StartReplay queues a replay: the scenario's workflow run once per ended
// instance, answered from that instance's record, its signals, approvals,
// children and answers, and reporting where it leaves the record. It asks no
// model and reads nothing live, and like a simulation it writes only its own
// rows. The sources are read here only to be checked and identified; the job
// reads the data itself (see replayJob).
func (e *Engine) StartReplay(ctx context.Context, tenantID string, actor Actor, req ReplayRequest) (ReplayRecord, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return ReplayRecord{}, err
	}
	if err := requireReplay(actor); err != nil {
		return ReplayRecord{}, err
	}
	if req.Scenario == nil {
		return ReplayRecord{}, invalidf("scenario is required")
	}
	if req.Scenario.Replay == nil {
		return ReplayRecord{}, invalidf("scenario: replay: add a replay block (replay: {}) to make this a replay")
	}
	switch {
	case len(req.Instances) > 0 && req.Window != nil:
		return ReplayRecord{}, invalidf("name instances or a window, not both")
	case len(req.Instances) == 0 && req.Window == nil:
		return ReplayRecord{}, invalidf("a replay needs ended instances to answer from: name instances or a window (without one it is a simulation)")
	case len(req.Instances) > MaxReplaySources:
		return ReplayRecord{}, invalidf("a replay runs at most %d instances, not %d", MaxReplaySources, len(req.Instances))
	}
	if w := req.Window; w != nil {
		if w.Since.IsZero() || w.Until.IsZero() || !w.Since.Before(w.Until) {
			return ReplayRecord{}, invalidf("window: since must be before until")
		}
		if w.Limit < 0 || w.Limit > MaxReplaySources {
			return ReplayRecord{}, invalidf("window: limit must be between 1 and %d", MaxReplaySources)
		}
	}

	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return ReplayRecord{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a committed tx makes this a no-op

	prep, err := e.prepareSim(ctx, tx, tenantID, req.Scenario, req.Definition, true)
	if err != nil {
		return ReplayRecord{}, err
	}
	var policy string
	if err := tx.QueryRow(ctx, `SELECT policy::text FROM tenants WHERE id = $1`, tenantID).Scan(&policy); errors.Is(err, pgx.ErrNoRows) {
		return ReplayRecord{}, ErrNotFound
	} else if err != nil {
		return ReplayRecord{}, err
	}
	if _, err := parseTenantPolicy(json.RawMessage(policy)); err != nil {
		return ReplayRecord{}, err
	}

	ids, err := resolveSourceIDs(ctx, tx, tenantID, prep.def, req.Instances, req.Window, defaultReplayWindow, true)
	if err != nil {
		return ReplayRecord{}, err
	}
	sources := make([]replaySource, 0, len(ids))
	for _, id := range ids {
		src, err := e.replaySourceOf(ctx, tx, tenantID, prep.def, id)
		if err != nil {
			return ReplayRecord{}, err
		}
		sources = append(sources, src)
	}
	srcJSON, err := json.Marshal(sources)
	if err != nil {
		return ReplayRecord{}, err
	}

	// The count and the insert are one decision, under the lock simulations and
	// shadow runs take, so the three kinds share one quota.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "simulations/"+tenantID); err != nil {
		return ReplayRecord{}, err
	}
	var active int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM simulations WHERE tenant_id = $1 AND status IN ('queued', 'running')`, tenantID).Scan(&active); err != nil {
		return ReplayRecord{}, err
	}
	if active >= e.opts.MaxActiveSimulations {
		return ReplayRecord{}, fmt.Errorf("%w: this tenant already has %d queued or running; wait for one to finish", ErrQuota, active)
	}
	var id string
	if err := tx.QueryRow(ctx,
		`INSERT INTO simulations (tenant_id, created_by, scenario, definition, policy, runs, status, kind, sources, expires_at)
		 VALUES ($1, $2, $3::json, $4::json, $5::json, $6, 'queued', 'replay', $7::json, $8) RETURNING id::text`,
		tenantID, actor.Name, string(prep.scenarioJSON), string(prep.definitionJSON), policy, len(sources), string(srcJSON),
		e.now().Add(e.opts.ReplayRetention)).Scan(&id); err != nil {
		return ReplayRecord{}, fmt.Errorf("workflow: insert replay: %w", err)
	}
	for run := 1; run <= len(sources); run++ {
		if _, err := e.river.InsertTx(ctx, tx, SimulationRunArgs{SimulationID: id, Run: run}, nil); err != nil {
			return ReplayRecord{}, fmt.Errorf("workflow: enqueue replay run: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return ReplayRecord{}, err
	}
	return e.readReplay(ctx, tenantID, id)
}

// replaySourceOf checks that an instance can be replayed and identifies its
// record. Every refusal names the instance and what to do instead.
func (e *Engine) replaySourceOf(ctx context.Context, tx pgx.Tx, tenantID string, def Definition, id string) (replaySource, error) {
	row, err := loadInstanceRow(ctx, tx, tenantID, id)
	if err != nil {
		return replaySource{}, err
	}
	switch {
	case row.Child:
		return replaySource{}, invalidf("instances: %s is a child of another instance; replay the top-level instance that started it", id)
	case !row.workflow():
		return replaySource{}, invalidf("instances: %s is an agent: an agent's calls follow what its model wrote, so replaying it with a changed prompt or model needs the model probe; for a new agent version on real inputs start a shadow run", id)
	case row.DefID != def.ID:
		return replaySource{}, invalidf("instances: %s is an instance of %s, not of %s", id, row.DefID, def.ID)
	}
	switch Status(row.Status) {
	case StatusCompleted, StatusFailed, StatusKilled:
	default:
		return replaySource{}, invalidf("instances: %s is %s, and a replay answers from a finished record; check a waiting instance against a new version with a migration dry run (`workflow migrate --dry-run`)", id, row.Status)
	}
	rec, why, err := readReplayRecord(ctx, tx, row.ID)
	if err != nil {
		return replaySource{}, err
	}
	if why != "" {
		return replaySource{}, invalidf("instances: %s: %s", id, why)
	}
	src := replaySource{
		InstanceID: row.ID, Version: row.Version, CreatedAt: row.Created,
		Record: replayPointer{Seq: rec.Seq, Calls: len(rec.Calls), Fingerprint: rec.Fingerprint},
	}
	if row.foreign != nil {
		// The webhook's body is kept redacted where it is stored, so an
		// argument built from a masked value will not match its record.
		src.Origin = scenario.OriginWebhook
		src.Limited = append(src.Limited, "input_redacted_at_rest")
	}
	var asked int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM inputs WHERE agent_id = $1 AND status = 'answered'`, row.ID).Scan(&asked); err != nil {
		return replaySource{}, err
	}
	if asked > 0 {
		src.Limited = append(src.Limited, "ask_answers_redacted_at_rest")
	}
	redact := func(raw []byte) (json.RawMessage, error) {
		out, err := redactJSONValues(e.opts.Redactor, raw)
		if err != nil {
			return nil, invalidf("instances: %s cannot be stored redacted: %v", id, err)
		}
		return out, nil
	}
	if src.Real, err = e.realSideOf(ctx, tx, row.ID, KindWorkflow, redact); err != nil {
		return replaySource{}, err
	}
	return src, nil
}

const replayCols = simBaseCols + `, s.expires_at, coalesce(json_array_length(s.sources), 0)`

func scanReplay(row pgx.Row) (ReplayRecord, error) {
	var r ReplayRecord
	err := row.Scan(&r.ID, &r.Status, &r.Scenario, &r.CreatedBy, &r.Failure, &r.Runs, &r.FinishedRuns, &r.Passed,
		&r.Definition.ID, &r.Definition.Version, &r.Definition.Draft, &r.CreatedAt, &r.StartedAt, &r.FinishedAt,
		&r.ExpiresAt, &r.Sources)
	if errors.Is(err, pgx.ErrNoRows) {
		return ReplayRecord{}, ErrNotFound
	}
	return r, err
}

func (e *Engine) readReplay(ctx context.Context, tenantID, id string) (ReplayRecord, error) {
	rec, err := scanReplay(e.pool.QueryRow(ctx,
		`SELECT `+replayCols+` FROM simulations s WHERE s.id = $1 AND s.tenant_id = $2 AND s.kind = 'replay'`, id, tenantID))
	if err != nil {
		return ReplayRecord{}, err
	}
	err = e.loadReport(ctx, &rec.SimulationRecord)
	return rec, err
}

// ReplayRun returns a replay of the tenant, with its report once done.
func (e *Engine) ReplayRun(ctx context.Context, tenantID string, actor Actor, id string) (ReplayRecord, error) {
	if err := requireReplay(actor); err != nil {
		return ReplayRecord{}, err
	}
	if err := notFoundIfNotUUID(tenantID, id); err != nil {
		return ReplayRecord{}, err
	}
	return e.readReplay(ctx, tenantID, id)
}

// Replays lists the tenant's replays, newest first, without reports.
func (e *Engine) Replays(ctx context.Context, tenantID string, actor Actor, limit int) ([]ReplayRecord, error) {
	if err := requireReplay(actor); err != nil {
		return nil, err
	}
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := e.pool.Query(ctx,
		`SELECT `+replayCols+` FROM simulations s WHERE s.tenant_id = $1 AND s.kind = 'replay' ORDER BY s.created_at DESC, s.id LIMIT $2`, tenantID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ReplayRecord{}
	for rows.Next() {
		r, err := scanReplay(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteReplay deletes a replay and its report now, not at expiry.
func (e *Engine) DeleteReplay(ctx context.Context, tenantID string, actor Actor, id string) error {
	if err := requireReplay(actor); err != nil {
		return err
	}
	if err := notFoundIfNotUUID(tenantID, id); err != nil {
		return err
	}
	tag, err := e.pool.Exec(ctx, `DELETE FROM simulations WHERE id = $1 AND tenant_id = $2 AND kind = 'replay'`, id, tenantID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// replayInputs is what the job reads from production for one source.
type replayInputs struct {
	start     rawStart
	signals   []shadowSignal
	approvals map[string]scenario.ApprovalAnswers
	ask       []scenario.AskAnswer
	children  map[string][]scenario.Answer
	record    replayRecord
}

// readReplayInputs reads, raw and live, everything the replay is answered from.
// Raw because a replay compares argument hashes: a value the redactor masked
// would make every argument built from it a divergence nobody caused. The data
// stays in this job's memory, as it does when the engine runs the instance, and
// what leaves is the report, through redactReport.
func (e *Engine) readReplayInputs(ctx context.Context, q pgstore.Querier, tenant string, src replaySource, def Definition, agents map[string]Definition) (in replayInputs, refusal string, err error) {
	row, err := loadInstanceRow(ctx, q, tenant, src.InstanceID)
	if errors.Is(err, ErrNotFound) {
		return in, "the instance no longer exists; queue the replay again", nil
	}
	if errors.Is(err, ErrErased) {
		return in, "the contents of the instance were erased; there is nothing left to replay", nil
	}
	if err != nil {
		return in, "", err
	}
	if in.start, err = row.start(true); err != nil {
		return in, err.Error(), nil
	}
	// Reading the record first and comparing its fingerprint before anything
	// else is read: a record that changed is not the one the person asked about.
	rec, why, err := readReplayRecord(ctx, q, row.ID)
	if err != nil {
		return in, "", err
	}
	if why != "" {
		return in, why, nil
	}
	if rec.Fingerprint != src.Record.Fingerprint {
		return in, "the instance's record changed since the replay was queued; queue it again", nil
	}
	in.record = rec

	names, err := e.definitionSignals(def)
	if err != nil {
		return in, "", err
	}
	raw := func(b []byte) (json.RawMessage, error) { return b, nil }
	if in.signals, _, err = sourceSignals(ctx, q, row.ID, row.Created, names, raw); err != nil {
		return in, "", err
	}

	// Approvals in the order the script asked them; one still pending (or given
	// up on) is where the instance stopped, so the replay waits there too.
	in.approvals = map[string]scenario.ApprovalAnswers{}
	rows, err := q.Query(ctx,
		`SELECT func, status, role, decision_reason, edits::text, stage FROM approvals WHERE agent_id = $1 ORDER BY script_seq, call_index`, row.ID)
	if err != nil {
		return in, "", err
	}
	for rows.Next() {
		var fn, status string
		var role, reason, edits *string
		var stage int
		if err := rows.Scan(&fn, &status, &role, &reason, &edits, &stage); err != nil {
			rows.Close()
			return in, "", err
		}
		a := scenario.ApprovalAnswer{}
		switch status {
		case "approved":
			a.Decision = scenario.DecisionApprove
			if edits != nil {
				if err := json.Unmarshal([]byte(*edits), &a.Edits); err != nil {
					rows.Close()
					return in, "", err
				}
			}
			if role != nil {
				a.Role = *role
			}
		case "denied":
			a.Decision = scenario.DecisionDeny
			if reason != nil {
				a.Reason = *reason
			}
		case "expired":
			a.Decision = scenario.DecisionExpire
		case "withdrawn":
			a.Decision = scenario.DecisionWithdraw
			if reason != nil {
				a.Reason = *reason
			}
		default:
			status = ""
		}
		if status == "" {
			break
		}
		aa := in.approvals[fn]
		// The roles that let their deadline pass before the one who ended it.
		for range stage {
			aa.Each = append(aa.Each, scenario.ApprovalAnswer{Decision: scenario.DecisionExpire})
		}
		aa.Each = append(aa.Each, a)
		in.approvals[fn] = aa
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return in, "", err
	}

	rows, err = q.Query(ctx,
		`SELECT answer::text FROM inputs WHERE agent_id = $1 AND status = 'answered' ORDER BY script_seq, call_index`, row.ID)
	if err != nil {
		return in, "", err
	}
	for rows.Next() {
		var ans *string
		if err := rows.Scan(&ans); err != nil {
			rows.Close()
			return in, "", err
		}
		a := json.RawMessage(`null`)
		if ans != nil {
			a = json.RawMessage(*ans)
		}
		in.ask = append(in.ask, scenario.AskAnswer{Answer: a})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return in, "", err
	}

	// Children by agent name in the order they were started. A name the
	// replayed version does not declare is dropped: it could never be asked.
	in.children = map[string][]scenario.Answer{}
	deliveredErr := deliveredChildErrors(rec.Calls)
	rows, err = q.Query(ctx,
		`SELECT id::text, definition_id, status, output, failure FROM agents WHERE parent_id = $1 ORDER BY parent_seq, parent_index`, row.ID)
	if err != nil {
		return in, "", err
	}
	for rows.Next() {
		var cid, name, status string
		var output, failure *string
		if err := rows.Scan(&cid, &name, &status, &output, &failure); err != nil {
			rows.Close()
			return in, "", err
		}
		if _, declared := agents[name]; !declared {
			continue
		}
		var a scenario.Answer
		switch Status(status) {
		case StatusCompleted:
			text := ""
			if output != nil {
				text = *output
			}
			a.Returns, _ = json.Marshal(text)
		case StatusFailed:
			why := "the agent failed"
			if failure != nil {
				why = *failure
			}
			a.Error = &why
		default:
			// Killed, or not ended when the instance was. What the script was
			// told is in the wait that delivered it; with no such wait the
			// parent itself was killed while waiting, and the child never
			// answered anything.
			told, delivered := deliveredErr[cid]
			switch {
			case !delivered:
				a.Pending = true
			case unfinishedText[told]:
				// Cut off by the wait itself (a race lost, a timeout).
				a.Never, a.Error = true, &told
			default:
				// Ended killed on its own (an operator) before the wait was decided.
				a.Killed, a.Error = true, &told
			}
		}
		in.children[name] = append(in.children[name], a)
	}
	rows.Close()
	return in, "", rows.Err()
}

// unfinishedText is what a wait tells the script about a child it ended
// without (the engine's own wording).
var unfinishedText = func() map[string]bool {
	m := map[string]bool{}
	for _, mode := range []string{waitModeRace, waitModeCancel, waitModeAll} {
		for _, timedOut := range []bool{false, true} {
			s, _ := unfinishedChildResult("", "", mode, timedOut)["error"].(string)
			m[s] = true
		}
	}
	return m
}()

// deliveredChildErrors reads what each delivered wf.wait told the script about
// the children that did not end well, by child id. A child absent from every
// delivered wait was never reported to the script.
func deliveredChildErrors(calls map[int]sandbox.CallRecord) map[string]string {
	out := map[string]string{}
	for _, c := range calls {
		if c.Name != "wf.wait" || c.Err != "" {
			continue
		}
		var v struct {
			Results []struct {
				ID    string `json:"id"`
				OK    bool   `json:"ok"`
				Error string `json:"error"`
			} `json:"results"`
		}
		if json.Unmarshal(c.Result, &v) != nil {
			continue
		}
		for _, r := range v.Results {
			if !r.OK {
				out[r.ID] = r.Error
			}
		}
	}
	return out
}

// replayJob runs one run of a replay: the stored scenario answered from the
// source instance's record. A panic costs one run, as in simulateJob.
func (e *Engine) replayJob(ctx context.Context, args SimulationRunArgs, scJSON, defJSON, polJSON, tenant string, sources []replaySource) (res scenario.Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	if e.hooks.beforeSimulate != nil {
		e.hooks.beforeSimulate(args.SimulationID, args.Run)
	}
	sc, err := scenario.Parse([]byte(scJSON))
	if err != nil {
		return res, fmt.Errorf("stored scenario: %w", err)
	}
	doc, agents, err := readSnapshot(defJSON)
	if err != nil {
		return res, fmt.Errorf("stored definition: %w", err)
	}
	if _, err := parseTenantPolicy(json.RawMessage(polJSON)); err != nil {
		return res, err
	}
	if args.Run < 1 || args.Run > len(sources) {
		return res, fmt.Errorf("run %d has no source (%d stored)", args.Run, len(sources))
	}
	src := sources[args.Run-1]
	ref := &scenario.SourceRef{InstanceID: src.InstanceID, Version: src.Version, CreatedAt: src.CreatedAt}
	// A refusal here is not a failure to retry: the same read would say the same.
	refused := func(why string) (scenario.Result, error) {
		return scenario.Result{Run: args.Run, Status: scenario.StatusError, Failure: why, Source: ref}, nil
	}

	def := doc.definition()
	in, why, err := e.readReplayInputs(ctx, e.pool, tenant, src, def, agents)
	if err != nil {
		return res, err
	}
	if why != "" {
		return refused(why)
	}

	run, err := shadowRunScenario(sc, shadowSource{Input: in.start.Input, Origin: in.start.Origin, Signals: in.signals})
	if err != nil {
		return res, err
	}
	run.Answers = scenario.Answers{Approvals: in.approvals, Ask: in.ask}
	if len(in.children) > 0 {
		run.Agents = make(map[string]scenario.AgentAnswer, len(in.children))
		for _, name := range slices.Sorted(maps.Keys(in.children)) {
			run.Agents[name] = scenario.AgentAnswer{Sequence: in.children[name]}
		}
	}

	o := withSimDefaults(e.opts)
	rr := &replayRun{
		Calls: in.record.Calls, Old: in.record.Old, Seed: in.record.Seed,
		Clock:    time.UnixMilli(in.record.ClockMs).UTC(),
		Instance: src.InstanceID, Seq: in.record.Seq,
	}
	sim := SimulationInput{Scenario: run, Definition: def, Policy: json.RawMessage(polJSON), Agents: agents, replayRun: rr}
	res = simulateRun(ctx, o, sim, args.Run)
	res.Source = ref
	if res.Replay != nil {
		res.Replay.Limited = append(res.Replay.Limited, src.Limited...)
	}

	rep, err := redactReport(o, scenario.NewReport(sc.Name, scenario.DefinitionRef{}, []scenario.Result{res}))
	if err != nil {
		return res, err
	}
	out := rep.Runs[0]
	if src.Real != nil {
		// After redaction on both sides, as a shadow run does: the real side was
		// stored redacted.
		d := scenario.Diff(*src.Real, out)
		out.Diff = &d
	}
	return out, nil
}
