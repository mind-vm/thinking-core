package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/workflow/pgstore"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// ShadowRole is the role that may start, read, list and delete shadow runs
// (besides the tenant's admin). It is a production-data role: a shadow report
// carries what real instances were told and what real systems answered, so it
// is never one to hand to an authoring assistant, which holds the simulator
// role and must not be able to read one.
const ShadowRole = "shadow"

// MaxShadowSources caps the real instances one shadow run replays. Each is a
// run against production reads and a paid model, so the bound is small.
const MaxShadowSources = 20

// ShadowWindow selects the newest top-level instances of the definition
// created in [Since, Until), at most Limit of them (default and cap
// MaxShadowSources).
type ShadowWindow struct {
	Since, Until time.Time
	Limit        int
}

// ShadowRequest is what StartShadowRun takes: a scenario with a shadow block,
// optionally a draft definition (as in a simulation), and which real instances
// to replay: Instances by id, or a Window, or neither, when the scenario's own
// input is the one run.
type ShadowRequest struct {
	Scenario   *scenario.Scenario
	Definition *Definition
	Instances  []string
	Window     *ShadowWindow
}

// ShadowRecord is a shadow run as the API shows it.
type ShadowRecord struct {
	SimulationRecord
	Hosts      []string
	Sources    int
	CostMicros int64
	ExpiresAt  *time.Time
}

// shadowSource is one real instance as it was when the run was queued, redacted.
// An object and not the bare input so that more (the instance's own outcome,
// for a diff) can be added without a migration.
type shadowSource struct {
	InstanceID string    `json:"instance_id"`
	Version    int       `json:"version"`
	CreatedAt  time.Time `json:"created_at"`
	// Origin is webhook for an instance a third party started: its input is
	// foreign text, and a replay that forgot that would hand it to the model
	// as something a person typed.
	Origin  string          `json:"origin,omitempty"`
	Input   json.RawMessage `json:"input"`
	State   json.RawMessage `json:"state,omitempty"`
	Signals []shadowSignal  `json:"signals,omitempty"`
	// IgnoredSignals are names the replayed definition no longer waits for.
	IgnoredSignals []string `json:"ignored_signals,omitempty"`
	// Real is what the instance itself did, for the diff. A pointer so a run
	// queued before it existed has none, and its report simply has no diff.
	Real *scenario.RealSide `json:"real,omitempty"`
}

type shadowSignal struct {
	Name    string          `json:"name"`
	Payload json.RawMessage `json:"payload"`
	AtMs    int64           `json:"at_ms"`
}

func (a Actor) mayShadow() bool {
	return a.Admin || slices.Contains(a.Roles, ShadowRole)
}

func requireShadow(actor Actor) error {
	if !actor.mayShadow() {
		return fmt.Errorf("%w: shadow runs read production data; they need the %q role", ErrForbidden, ShadowRole)
	}
	return nil
}

// StartShadowRun queues a shadow run: the scenario run once per real instance,
// with the instance's input, origin and signals, on the real model, reading
// real systems for the functions that declared that safe. Like a simulation it
// snapshots everything it depends on here, and it writes only its own rows.
//
// It refuses what it could not carry out safely: hosts the tenant does not
// allow, a tenant with no shadow budget (fail closed: an unset budget is not an
// unlimited one), and sources that are not a plain top-level instance of the
// same definition.
func (e *Engine) StartShadowRun(ctx context.Context, tenantID string, actor Actor, req ShadowRequest) (ShadowRecord, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return ShadowRecord{}, err
	}
	if err := requireShadow(actor); err != nil {
		return ShadowRecord{}, err
	}
	if req.Scenario == nil {
		return ShadowRecord{}, invalidf("scenario is required")
	}
	if req.Scenario.Replay != nil {
		return ShadowRecord{}, invalidf("scenario: replay: a replay answers from an ended instance's record; start it with POST /v1/replays or `workflow replay`")
	}
	if req.Scenario.Shadow == nil {
		return ShadowRecord{}, invalidf("scenario: shadow: add a shadow block (shadow: {hosts: [...]}) to make this a shadow run")
	}
	if len(req.Instances) > 0 && req.Window != nil {
		return ShadowRecord{}, invalidf("name instances or a window, not both")
	}
	if len(req.Instances) > MaxShadowSources {
		return ShadowRecord{}, invalidf("a shadow run replays at most %d instances, not %d", MaxShadowSources, len(req.Instances))
	}
	if w := req.Window; w != nil {
		if w.Since.IsZero() || w.Until.IsZero() || !w.Since.Before(w.Until) {
			return ShadowRecord{}, invalidf("window: since must be before until")
		}
		if w.Limit < 0 || w.Limit > MaxShadowSources {
			return ShadowRecord{}, invalidf("window: limit must be between 1 and %d", MaxShadowSources)
		}
	}
	sourced := len(req.Instances) > 0 || req.Window != nil

	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return ShadowRecord{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a committed tx makes this a no-op

	prep, err := e.prepareSim(ctx, tx, tenantID, req.Scenario, req.Definition, sourced)
	if err != nil {
		return ShadowRecord{}, err
	}
	// Fail closed on money: with no price a call costs nothing, so the ledger
	// and the run cap would never bind and the run could spend without limit.
	// The caller may supply a draft, so this is checked on what will run, the
	// definition and every agent it may call (they run on the real client).
	if err := requirePriced(prep.def); err != nil {
		return ShadowRecord{}, err
	}
	for _, name := range slices.Sorted(maps.Keys(prep.agents)) {
		if err := requirePriced(prep.agents[name]); err != nil {
			return ShadowRecord{}, err
		}
	}
	var policy string
	var budget *int64
	if err := tx.QueryRow(ctx, `SELECT policy::text, shadow_budget_micros_month FROM tenants WHERE id = $1`, tenantID).Scan(&policy, &budget); errors.Is(err, pgx.ErrNoRows) {
		return ShadowRecord{}, ErrNotFound
	} else if err != nil {
		return ShadowRecord{}, err
	}
	pol, err := parseTenantPolicy(json.RawMessage(policy))
	if err != nil {
		return ShadowRecord{}, err
	}
	if budget == nil {
		return ShadowRecord{}, invalidf("this tenant has no shadow budget: set tenants.shadow_budget_micros_month (workflow tenant shadow-budget) before a shadow run may spend on a real model")
	}
	hosts := prep.sc.Shadow.Hosts
	for _, h := range hosts {
		// The tenant's own rule for what may be reached unasked: a shadow run
		// is a way to reach a host without a person approving each call, so it
		// may name only hosts a person already allowed.
		if !slices.ContainsFunc(pol.AllowHosts, func(a string) bool { return strings.EqualFold(a, h) }) {
			return ShadowRecord{}, invalidf("scenario: shadow.hosts: %q is not in this tenant's allow_hosts; a shadow run may reach only hosts the tenant allows", h)
		}
	}

	var sources []shadowSource
	if sourced {
		if sources, err = e.resolveShadowSources(ctx, tx, tenantID, prep.def, req); err != nil {
			return ShadowRecord{}, err
		}
	}
	runs := max(len(sources), 1)
	var srcJSON *string
	if sources != nil {
		b, err := json.Marshal(sources)
		if err != nil {
			return ShadowRecord{}, err
		}
		s := string(b)
		srcJSON = &s
	}

	// The count and the insert are one decision, as in a simulation; the lock
	// is the same one, so the two kinds share the quota.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "simulations/"+tenantID); err != nil {
		return ShadowRecord{}, err
	}
	var active int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM simulations WHERE tenant_id = $1 AND status IN ('queued', 'running')`, tenantID).Scan(&active); err != nil {
		return ShadowRecord{}, err
	}
	if active >= e.opts.MaxActiveSimulations {
		return ShadowRecord{}, fmt.Errorf("%w: this tenant already has %d queued or running; wait for one to finish", ErrQuota, active)
	}
	var id string
	if err := tx.QueryRow(ctx,
		`INSERT INTO simulations (tenant_id, created_by, scenario, definition, policy, runs, status, kind, sources, hosts, expires_at)
		 VALUES ($1, $2, $3::json, $4::json, $5::json, $6, 'queued', 'shadow', $7::json, $8, $9) RETURNING id::text`,
		tenantID, actor.Name, string(prep.scenarioJSON), string(prep.definitionJSON), policy, runs, srcJSON, nonNil(hosts),
		e.now().Add(e.opts.ShadowRetention)).Scan(&id); err != nil {
		return ShadowRecord{}, fmt.Errorf("workflow: insert shadow run: %w", err)
	}
	for run := 1; run <= runs; run++ {
		if _, err := e.river.InsertTx(ctx, tx, SimulationRunArgs{SimulationID: id, Run: run}, nil); err != nil {
			return ShadowRecord{}, fmt.Errorf("workflow: enqueue shadow run: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return ShadowRecord{}, err
	}
	return e.readShadow(ctx, tenantID, id)
}

// SetShadowBudget sets what a tenant's shadow runs may spend on a real model
// in a calendar month, in micros; nil clears it, which makes every shadow run
// of the tenant refuse to start. It is the operator's, not the tenant's: the
// API has no route for it, because a tenant that could raise its own limit
// would have none.
func (e *Engine) SetShadowBudget(ctx context.Context, tenantID string, micros *int64) error {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return err
	}
	if micros != nil && *micros < 0 {
		return invalidf("shadow budget must not be negative")
	}
	tag, err := e.pool.Exec(ctx, `UPDATE tenants SET shadow_budget_micros_month = $2 WHERE id = $1`, tenantID, micros)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// SetProbeBudget is SetShadowBudget for model probes: the same fail-closed
// rule (nil refuses every server-side probe) and the same reason it is the
// operator's alone. The two budgets are separate on purpose, so a CI loop of
// probes cannot use up what the checks before go-live were given.
func (e *Engine) SetProbeBudget(ctx context.Context, tenantID string, micros *int64) error {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return err
	}
	if micros != nil && *micros < 0 {
		return invalidf("probe budget must not be negative")
	}
	tag, err := e.pool.Exec(ctx, `UPDATE tenants SET probe_budget_micros_month = $2 WHERE id = $1`, tenantID, micros)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func requirePriced(d Definition) error {
	p, err := parsePricing(d.Pricing)
	if err != nil || (p.InputMicrosPerMTok <= 0 && p.OutputMicrosPerMTok <= 0) {
		return invalidf("definition %s has no pricing: a run on the real model spends money; give the definition pricing (input_micros_per_mtok, output_micros_per_mtok)", d.ID)
	}
	return nil
}

// resolveSourceIDs turns a request's instances or window into the ids to
// replay. A window takes the newest top-level instances of the definition, and
// only ended ones when endedOnly (a replay answers from a finished record).
func resolveSourceIDs(ctx context.Context, q pgstore.Querier, tenantID string, def Definition, instances []string, w *ShadowWindow, defaultLimit int, endedOnly bool) ([]string, error) {
	ids := slices.Clone(instances)
	if w != nil {
		limit := w.Limit
		if limit == 0 {
			limit = defaultLimit
		}
		ended := ""
		if endedOnly {
			ended = ` AND status IN ('completed', 'failed', 'killed')`
		}
		rows, err := q.Query(ctx,
			`SELECT id::text FROM agents WHERE tenant_id = $1 AND definition_id = $2 AND parent_id IS NULL AND erased_at IS NULL`+ended+`
			   AND created_at >= $3 AND created_at < $4 ORDER BY created_at DESC, id LIMIT $5`,
			tenantID, def.ID, w.Since, w.Until, limit)
		if err != nil {
			return nil, err
		}
		if ids, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			what := "instance"
			if endedOnly {
				what = "ended instance"
			}
			return nil, invalidf("window: no %s of %s was created in it; widen since/until", what, def.ID)
		}
	}
	seen := map[string]bool{}
	for i, id := range ids {
		if err := notFoundIfNotUUID(id); err != nil {
			return nil, err
		}
		// One spelling: the uuid column finds an uppercase id too, and a list
		// naming one instance twice in two cases is still a duplicate.
		id = strings.ToLower(id)
		if seen[id] {
			return nil, invalidf("instances: %s is listed twice", id)
		}
		seen[id] = true
		ids[i] = id
	}
	return ids, nil
}

// definitionSignals is the signal names the definition waits for; a draft has
// recorded none, so they are read from its code, as publishing does.
func (e *Engine) definitionSignals(def Definition) ([]string, error) {
	if def.Kind != KindWorkflow || def.Signals != nil {
		return def.Signals, nil
	}
	var names []string
	lang, err := languageOf(&e.opts, def)
	if err == nil {
		names, err = lang.Signals(def.Code)
	}
	if err != nil {
		return nil, invalidf("definition %s: %v", def.ID, err)
	}
	return names, nil
}

// resolveShadowSources reads the real instances to replay and snapshots each,
// redacted. Every refusal names the instance and what to do instead.
func (e *Engine) resolveShadowSources(ctx context.Context, tx pgx.Tx, tenantID string, def Definition, req ShadowRequest) ([]shadowSource, error) {
	ids, err := resolveSourceIDs(ctx, tx, tenantID, def, req.Instances, req.Window, MaxShadowSources, false)
	if err != nil {
		return nil, err
	}
	signalNames, err := e.definitionSignals(def)
	if err != nil {
		return nil, err
	}
	out := make([]shadowSource, 0, len(ids))
	for _, id := range ids {
		src, err := e.shadowSourceOf(ctx, tx, tenantID, def, id, signalNames)
		if err != nil {
			return nil, err
		}
		out = append(out, src)
	}
	return out, nil
}

// instanceRow is the columns of an instance that say what it was and how it
// started, exactly as stored (nothing here is redacted).
type instanceRow struct {
	ID, DefID, Status       string
	Version                 int
	Child                   bool
	Created                 time.Time
	foreign, body, state, k *string
}

// loadInstanceRow reads one instance of the tenant; another tenant's is
// ErrNotFound, as everywhere: its existence is not the caller's to know.
func loadInstanceRow(ctx context.Context, q pgstore.Querier, tenantID, id string) (instanceRow, error) {
	var r instanceRow
	var erased bool
	err := q.QueryRow(ctx,
		`SELECT a.id::text, a.definition_id, a.definition_version, a.parent_id IS NOT NULL, a.created_at, a.status, a.erased_at IS NOT NULL, a.foreign_input::text,
		        (SELECT i.body FROM agent_inbox i WHERE i.agent_id = a.id ORDER BY i.id LIMIT 1),
		        (SELECT i.initial_state::text FROM agent_inbox i WHERE i.agent_id = a.id ORDER BY i.id LIMIT 1),
		        (SELECT d.kind FROM definitions d WHERE d.tenant_id = a.tenant_id AND d.id = a.definition_id AND d.version = a.definition_version)
		 FROM agents a WHERE a.id = $1 AND a.tenant_id = $2`, id, tenantID).
		Scan(&r.ID, &r.DefID, &r.Version, &r.Child, &r.Created, &r.Status, &erased, &r.foreign, &r.body, &r.state, &r.k)
	if errors.Is(err, pgx.ErrNoRows) {
		return instanceRow{}, ErrNotFound
	}
	if erased {
		return instanceRow{}, fmt.Errorf("%w: %s", ErrErased, id)
	}
	r.Created = r.Created.UTC()
	return r, err
}

// workflow says the instance ran as a workflow, which is the kind of the
// definition version it was started on.
func (r instanceRow) workflow() bool { return r.k != nil && *r.k == KindWorkflow }

// rawStart is what started an instance, unredacted. A shadow run redacts it
// before it is stored; a replay compares argument hashes, so it reads it raw at
// the job and never stores it.
type rawStart struct {
	Origin       string
	Input, State json.RawMessage
}

func (r instanceRow) start(wf bool) (rawStart, error) {
	var st rawStart
	switch {
	case r.foreign != nil:
		// The webhook's body, not the constant message the run started with,
		// and the origin that keeps the taint check treating it as foreign.
		st.Origin, st.Input = scenario.OriginWebhook, json.RawMessage(*r.foreign)
	case r.body == nil:
		return st, invalidf("instances: %s has no first message to replay", r.ID)
	case wf:
		if !json.Valid([]byte(*r.body)) {
			return st, invalidf("instances: %s has an input that is not JSON", r.ID)
		}
		st.Input = json.RawMessage(*r.body)
	default:
		st.Input, _ = json.Marshal(*r.body)
		if r.state != nil {
			st.State = json.RawMessage(*r.state)
		}
	}
	return st, nil
}

// sourceSignals reads the instance's signals as offsets from its start, those
// the replayed definition still waits for and the names it no longer does.
func sourceSignals(ctx context.Context, q pgstore.Querier, id string, created time.Time, names []string, redact func([]byte) (json.RawMessage, error)) (sigs []shadowSignal, ignored []string, err error) {
	rows, err := q.Query(ctx, `SELECT name, payload::text, created_at FROM signals WHERE agent_id = $1 ORDER BY id`, id)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name, payload string
		var at time.Time
		if err := rows.Scan(&name, &payload, &at); err != nil {
			return nil, nil, err
		}
		if !slices.Contains(names, name) {
			if !slices.Contains(ignored, name) {
				ignored = append(ignored, name)
			}
			continue
		}
		p, err := redact([]byte(payload))
		if err != nil {
			return nil, nil, err
		}
		// Offsets from the instance's start; one that arrived "before" it
		// (clock skew between two writers) is at the start.
		sigs = append(sigs, shadowSignal{Name: name, Payload: p, AtMs: max(at.Sub(created).Milliseconds(), 0)})
	}
	return sigs, ignored, rows.Err()
}

func (e *Engine) shadowSourceOf(ctx context.Context, tx pgx.Tx, tenantID string, def Definition, id string, signalNames []string) (shadowSource, error) {
	row, err := loadInstanceRow(ctx, tx, tenantID, id)
	if err != nil {
		return shadowSource{}, err
	}
	switch {
	case row.Child:
		// A child's first message is its parent's text; as a top-level input
		// it would turn a parent's foreign data into what a person typed.
		return shadowSource{}, invalidf("instances: %s is a child of another instance; replay the top-level instance that started it", id)
	case row.DefID != def.ID:
		return shadowSource{}, invalidf("instances: %s is an instance of %s, not of %s", id, row.DefID, def.ID)
	case row.workflow() != (def.Kind == KindWorkflow):
		return shadowSource{}, invalidf("instances: %s ran as a different kind than the definition being replayed", id)
	}
	src := shadowSource{InstanceID: id, Version: row.Version, CreatedAt: row.Created}
	redact := func(raw []byte) (json.RawMessage, error) {
		out, err := redactJSONValues(e.opts.Redactor, raw)
		if err != nil {
			return nil, invalidf("instances: %s cannot be stored redacted: %v", id, err)
		}
		return out, nil
	}
	st, err := row.start(def.Kind == KindWorkflow)
	if err != nil {
		return shadowSource{}, err
	}
	src.Origin = st.Origin
	if src.Input, err = redact(st.Input); err != nil {
		return shadowSource{}, err
	}
	if len(st.State) > 0 {
		if src.State, err = redact(st.State); err != nil {
			return shadowSource{}, err
		}
	}
	if src.Real, err = e.realSideOf(ctx, tx, id, def.Kind, redact); err != nil {
		return shadowSource{}, err
	}
	if def.Kind != KindWorkflow {
		return src, nil
	}
	src.Signals, src.IgnoredSignals, err = sourceSignals(ctx, tx, id, row.Created, signalNames, redact)
	return src, err
}

// realSideOf snapshots what the instance did, for the diff, redacted and
// bounded. Only its own calls, effects and approvals: a child's are its own
// instance's, and the child's start is counted in Agents.
func (e *Engine) realSideOf(ctx context.Context, tx pgx.Tx, id, kind string, redact func([]byte) (json.RawMessage, error)) (*scenario.RealSide, error) {
	real := &scenario.RealSide{
		Calls: []string{}, Effects: []scenario.RealEffect{}, Approvals: []scenario.RealApproval{}, Agents: map[string]int{},
	}
	var output *string
	if err := tx.QueryRow(ctx, `SELECT status, output FROM agents WHERE id = $1`, id).Scan(&real.Status, &output); err != nil {
		return nil, err
	}
	switch real.Status {
	case "completed", "failed", "killed":
	default:
		real.Incomplete = true
	}

	// An agent that was messaged again after its first answer has later turns
	// whose steps, calls and effects a one-turn replay never makes, so the real
	// side stops at the first answer and says so.
	limit := int64(math.MaxInt64)
	if kind != KindWorkflow {
		var first *int64
		var messages int
		if err := tx.QueryRow(ctx,
			`SELECT (SELECT min(seq) FROM steps WHERE session_id = $1 AND step_type = 'response'),
			        (SELECT count(*) FROM agent_inbox WHERE agent_id = $1)`, id).Scan(&first, &messages); err != nil {
			return nil, err
		}
		if first != nil && messages > 1 {
			limit, real.LaterTurnsIgnored = *first, true
		}
	}

	var raw []byte
	switch {
	case kind == KindWorkflow && output != nil:
		raw = []byte(*output)
		if !json.Valid(raw) {
			raw, _ = json.Marshal(*output)
		}
	case kind != KindWorkflow:
		var answer *string
		// The agent's answer is a response step, as the loop reports it: the
		// last one, or the first when later turns are ignored.
		q := `SELECT content FROM steps WHERE session_id = $1 AND step_type = 'response' AND seq <= $2 ORDER BY seq DESC LIMIT 1`
		if err := tx.QueryRow(ctx, q, id, limit).Scan(&answer); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if answer != nil {
			raw, _ = json.Marshal(*answer)
		}
	}
	switch {
	case len(raw) == 0:
	case len(raw) > scenario.MaxRealOutput:
		real.OutputTruncated = true
	default:
		var err error
		if real.Output, err = redact(raw); err != nil {
			return nil, err
		}
	}

	// pack_calls is the call cache: a call is in it once it reached an answer
	// source, so a denied or still-waiting call is not, and a Sensitive call
	// that is not a Write or Irreversible one is never stored. The shadow side
	// of the diff applies the same rule (scenario.Diff). Forgotten rows are
	// kept: the engine forgets a script's records when the script ends, so for
	// an ended instance every row is forgotten, and filtering them out left the
	// real side with no calls at all. Forgotten means done, not replaced; a
	// replaced record is overwritten in place under the same key.
	rows, err := tx.Query(ctx,
		`SELECT name FROM pack_calls WHERE session_id = $1 AND script_seq <= $2 ORDER BY script_seq, call_index LIMIT $3`,
		id, limit, scenario.MaxRealCalls+1)
	if err != nil {
		return nil, err
	}
	if real.Calls, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return nil, err
	}
	if len(real.Calls) > scenario.MaxRealCalls {
		real.Calls, real.CallsTruncated = real.Calls[:scenario.MaxRealCalls], true
	}

	rows, err = tx.Query(ctx, `SELECT name, args::text FROM outbox WHERE agent_id = $1 AND script_seq <= $2 ORDER BY script_seq, call_index LIMIT $3`,
		id, limit, scenario.MaxRealEffects+1)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var name, args string
		if err := rows.Scan(&name, &args); err != nil {
			rows.Close()
			return nil, err
		}
		a, err := clipRedactArgs(args, redact)
		if err != nil {
			rows.Close()
			return nil, err
		}
		real.Effects = append(real.Effects, scenario.RealEffect{Name: name, Args: a})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(real.Effects) > scenario.MaxRealEffects {
		real.Effects, real.EffectsTruncated = real.Effects[:scenario.MaxRealEffects], true
	}

	rows, err = tx.Query(ctx, `SELECT func, status FROM approvals WHERE agent_id = $1 AND script_seq <= $2 ORDER BY script_seq, call_index LIMIT $3`,
		id, limit, scenario.MaxRealApprovals+1)
	if err != nil {
		return nil, err
	}
	if real.Approvals, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (scenario.RealApproval, error) {
		var a scenario.RealApproval
		return a, r.Scan(&a.Func, &a.Status)
	}); err != nil {
		return nil, err
	}
	if len(real.Approvals) > scenario.MaxRealApprovals {
		real.Approvals, real.ApprovalsTruncated = real.Approvals[:scenario.MaxRealApprovals], true
	}

	rows, err = tx.Query(ctx, `SELECT definition_id, count(*) FROM agents WHERE parent_id = $1 GROUP BY definition_id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var def string
		var n int
		if err := rows.Scan(&def, &n); err != nil {
			return nil, err
		}
		real.Agents[def] = n
	}
	return real, rows.Err()
}

// clipRedactArgs makes an outbox args array what the shadow report's effect
// args are: each argument clipped as the report clips it, then redacted (the
// report is clipped before it is redacted too). Without the clip, a large body
// the report keeps only the start of would never equal its real counterpart,
// and the stored side would be as large as the body.
func clipRedactArgs(args string, redact func([]byte) (json.RawMessage, error)) (json.RawMessage, error) {
	var parts []json.RawMessage
	if err := json.Unmarshal([]byte(args), &parts); err != nil {
		return redact([]byte(args))
	}
	b, err := json.Marshal(clipArgs(parts))
	if err != nil {
		return nil, err
	}
	return redact(b)
}

// shadowRunScenario is the stored scenario for one source: its input, origin,
// state and signals replace whatever the file carried, which Validate forbids
// a shadow scenario to say but the placeholder input would otherwise leave.
func shadowRunScenario(sc *scenario.Scenario, src shadowSource) (*scenario.Scenario, error) {
	c := *sc
	c.Input, c.Origin, c.State = src.Input, src.Origin, nil
	if len(src.State) > 0 {
		if err := json.Unmarshal(src.State, &c.State); err != nil {
			return nil, fmt.Errorf("stored source state: %w", err)
		}
	}
	c.Signals = nil
	for _, g := range src.Signals {
		at := g.AtMs
		if limit := maxSimSignalAt.Milliseconds(); at > limit {
			at = limit
		}
		c.Signals = append(c.Signals, scenario.SignalAnswer{Name: g.Name, Payload: g.Payload, At: fmt.Sprintf("%dms", at)})
	}
	return &c, nil
}

// maxSimSignalAt mirrors the scenario's 365-day reach for a signal() timeout.
const maxSimSignalAt = 365 * 24 * time.Hour

const shadowCols = simBaseCols + `, s.cost_micros, s.hosts, s.expires_at, coalesce(json_array_length(s.sources), 0)`

func scanShadow(row pgx.Row) (ShadowRecord, error) {
	var r ShadowRecord
	err := row.Scan(&r.ID, &r.Status, &r.Scenario, &r.CreatedBy, &r.Failure, &r.Runs, &r.FinishedRuns, &r.Passed,
		&r.Definition.ID, &r.Definition.Version, &r.Definition.Draft, &r.CreatedAt, &r.StartedAt, &r.FinishedAt,
		&r.CostMicros, &r.Hosts, &r.ExpiresAt, &r.Sources)
	if errors.Is(err, pgx.ErrNoRows) {
		return ShadowRecord{}, ErrNotFound
	}
	if r.Hosts == nil {
		r.Hosts = []string{}
	}
	return r, err
}

func (e *Engine) readShadow(ctx context.Context, tenantID, id string) (ShadowRecord, error) {
	rec, err := scanShadow(e.pool.QueryRow(ctx,
		`SELECT `+shadowCols+` FROM simulations s WHERE s.id = $1 AND s.tenant_id = $2 AND s.kind = 'shadow'`, id, tenantID))
	if err != nil {
		return ShadowRecord{}, err
	}
	err = e.loadReport(ctx, &rec.SimulationRecord)
	return rec, err
}

// ShadowRun returns a shadow run of the tenant, with its report once done.
func (e *Engine) ShadowRun(ctx context.Context, tenantID string, actor Actor, id string) (ShadowRecord, error) {
	if err := requireShadow(actor); err != nil {
		return ShadowRecord{}, err
	}
	if err := notFoundIfNotUUID(tenantID, id); err != nil {
		return ShadowRecord{}, err
	}
	return e.readShadow(ctx, tenantID, id)
}

// ShadowRuns lists the tenant's shadow runs, newest first, without reports.
func (e *Engine) ShadowRuns(ctx context.Context, tenantID string, actor Actor, limit int) ([]ShadowRecord, error) {
	if err := requireShadow(actor); err != nil {
		return nil, err
	}
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := e.pool.Query(ctx,
		`SELECT `+shadowCols+` FROM simulations s WHERE s.tenant_id = $1 AND s.kind = 'shadow' ORDER BY s.created_at DESC, s.id LIMIT $2`, tenantID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ShadowRecord{}
	for rows.Next() {
		r, err := scanShadow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteShadowRun deletes a shadow run and its report now, not at expiry. What
// it spent stays in the month's ledger.
func (e *Engine) DeleteShadowRun(ctx context.Context, tenantID string, actor Actor, id string) error {
	if err := requireShadow(actor); err != nil {
		return err
	}
	if err := notFoundIfNotUUID(tenantID, id); err != nil {
		return err
	}
	tag, err := e.pool.Exec(ctx, `DELETE FROM simulations WHERE id = $1 AND tenant_id = $2 AND kind = 'shadow'`, id, tenantID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// purgeShadowRuns deletes the shadow runs and replays whose retention has
// passed, reports included (both hold production data). The ledger is a table of its own, so what they spent still counts
// against the month.
func (e *Engine) purgeShadowRuns(ctx context.Context) (int, error) {
	tag, err := e.pool.Exec(ctx, `DELETE FROM simulations WHERE kind IN ('shadow', 'replay') AND expires_at < $1`, e.now())
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}

// errShadowGone ends a run whose shadow run was deleted.
var errShadowGone = errors.New("workflow: the shadow run was deleted")

// watchShadow cancels the run when its row is gone, so a script that makes no
// model calls (and so never meets the meter) stops reading production too.
func (e *Engine) watchShadow(ctx context.Context, simID string, cancel context.CancelFunc) {
	t := time.NewTicker(shadowWatchEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			var live bool
			if err := e.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM simulations WHERE id = $1)`, simID).Scan(&live); err == nil && !live {
				cancel()
				return
			}
		}
	}
}

const shadowWatchEvery = time.Second

// meterKind is which budget a metered run spends from: the two kinds share one
// ledger table but not one budget, so a probe loop cannot use up what the
// shadow runs before go-live were given, nor the reverse.
type meterKind string

const (
	meterShadow meterKind = "shadow"
	meterProbe  meterKind = "probe"
)

// budgetColumn is the tenants column that holds the kind's monthly budget. A
// constant per kind and never built from input: it is spliced into SQL.
func (k meterKind) budgetColumn() string {
	if k == meterProbe {
		return "probe_budget_micros_month"
	}
	return "shadow_budget_micros_month"
}

// realMeter is the real model of one definition in a shadow run or a probe: it
// refuses a call once the month's budget of its kind or the definition's own
// cap is spent, and records what each call cost. The agent's meter cannot be
// reused, because it writes agents.budget_used_micros and tenant_usage, and a
// simulation has no agent row and must not touch the money production runs on.
//
// Like the agent's meter the check comes before the call and the record after
// it, so concurrent runs can overshoot by the calls in flight. The record is
// its own transaction, made as the call returns and not with the job's result:
// the provider bills a call whether or not the attempt that made it is kept, so
// a retry that repeats the run must find what the first attempt spent.
type realMeter struct {
	llm.Client
	e          *Engine
	kind       meterKind
	tenant     string
	simID      string
	pricing    Pricing
	pricingErr error
	// cap is the definition's Limits.BudgetMicros: what one run of it may spend.
	// Per attempt, not per run: this meter sees only its attempt's calls, and a
	// simulation job is retried up to 3 times, so a run may spend up to 3x the
	// cap in the worst case. The monthly ledger is the bound that holds.
	cap   *int64
	spent atomic.Int64
	// total is what every meter of the run spent, for the report.
	total *atomic.Int64
	// probeMax is probe.max_cost_micros: what the whole probe, over every run,
	// may spend. Read against simulations.cost_micros, which every run adds to.
	probeMax *int64
	// notes is a probe's account of what went wrong with the model, so the run
	// can end in error rather than count as a miss (see probeJob).
	notes *probeRunMeter
	// blind is set when a response carried no usage: the ledger counts tokens,
	// so a provider that reports none would make every call free.
	blind *atomic.Bool
}

func (e *Engine) newRealMeter(kind meterKind, tenant, simID string, def Definition, inner llm.Client, total *atomic.Int64) *realMeter {
	m := &realMeter{Client: inner, e: e, kind: kind, tenant: tenant, simID: simID, cap: def.Limits.BudgetMicros, total: total}
	m.pricing, m.pricingErr = parsePricing(def.Pricing)
	return m
}

func (m *realMeter) check(ctx context.Context) error {
	if m.pricingErr != nil {
		return fmt.Errorf("%w: %v", ErrPricingUnreadable, m.pricingErr)
	}
	if m.cap != nil && m.spent.Load() >= *m.cap {
		return fmt.Errorf("%w: this run has spent %d of the %d micros its definition allows", ErrBudgetExhausted, m.spent.Load(), *m.cap)
	}
	if m.blind != nil && m.blind.Load() {
		return fmt.Errorf("%w: the provider did not report usage, so the budget cannot hold", ErrBudgetExhausted)
	}
	var budget *int64
	var used, simCost int64
	var live bool
	// The column is the kind's constant, never input.
	err := m.e.pool.QueryRow(ctx,
		`SELECT s.id IS NOT NULL, coalesce(s.cost_micros, 0), t.`+m.kind.budgetColumn()+`,
		        coalesce((SELECT u.used_micros FROM simulation_usage u WHERE u.tenant_id = t.id AND u.period_start = $2 AND u.kind = $4), 0)
		 FROM tenants t LEFT JOIN simulations s ON s.id = $3 WHERE t.id = $1`,
		m.tenant, periodStart(m.e.now()), m.simID, string(m.kind)).Scan(&live, &simCost, &budget, &used)
	if err != nil {
		return fmt.Errorf("workflow: read %s budget: %w", m.kind, err)
	}
	if !live {
		// Deleted while it ran: nobody will read its result, and every further
		// call would spend money and read production for nothing.
		return errShadowGone
	}
	if budget == nil {
		// Cleared after the run was queued: fail closed, as the POST does.
		return fmt.Errorf("%w: this tenant has no %s budget", ErrBudgetExhausted, m.kind)
	}
	if used >= *budget {
		return fmt.Errorf("%w: the tenant has spent %d of %d micros of its %s budget this month", ErrBudgetExhausted, used, *budget, m.kind)
	}
	if m.probeMax != nil && simCost >= *m.probeMax {
		return fmt.Errorf("%w: the probe has spent %d of its %d micros", ErrBudgetExhausted, simCost, *m.probeMax)
	}
	return nil
}

func (m *realMeter) record(ctx context.Context, r llm.CompletionResponse) error {
	c := m.pricing.cost(r.InputTokens, r.OutputTokens)
	blind := m.blind != nil && r.InputTokens == 0 && r.OutputTokens == 0
	if blind {
		m.blind.Store(true)
	}
	if c > 0 {
		m.spent.Add(c)
		m.total.Add(c)
		m.write(ctx, c)
	}
	if blind {
		return fmt.Errorf("%w: the provider did not report usage, so the budget cannot hold", ErrBudgetExhausted)
	}
	return nil
}

func (m *realMeter) write(ctx context.Context, c int64) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	tx, err := m.e.pool.Begin(ctx)
	if err != nil {
		m.e.log.Error("workflow: simulation spend not recorded", "kind", m.kind, "simulation", m.simID, "micros", c, "error", err)
		return
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a committed tx makes this a no-op
	if _, err := tx.Exec(ctx, `UPDATE simulations SET cost_micros = cost_micros + $2 WHERE id = $1`, m.simID, c); err != nil {
		m.e.log.Error("workflow: simulation spend not recorded", "kind", m.kind, "simulation", m.simID, "micros", c, "error", err)
		return
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO simulation_usage (tenant_id, period_start, kind, used_micros) VALUES ($1, $2, $4, $3)
		 ON CONFLICT (tenant_id, period_start, kind) DO UPDATE SET used_micros = simulation_usage.used_micros + $3, updated_at = now()`,
		m.tenant, periodStart(m.e.now()), c, string(m.kind)); err != nil {
		m.e.log.Error("workflow: simulation spend not recorded", "kind", m.kind, "simulation", m.simID, "micros", c, "error", err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		m.e.log.Error("workflow: simulation spend not recorded", "kind", m.kind, "simulation", m.simID, "micros", c, "error", err)
	}
}

func (m *realMeter) note(err error) error {
	if m.notes != nil {
		return m.notes.note(err)
	}
	return err
}

func (m *realMeter) Complete(ctx context.Context, req llm.CompletionRequest) (llm.CompletionResponse, error) {
	if err := m.check(ctx); err != nil {
		return llm.CompletionResponse{}, m.note(err)
	}
	r, err := m.Client.Complete(ctx, req)
	if err != nil {
		return r, m.note(err)
	}
	return r, m.note(m.record(ctx, r))
}

func (m *realMeter) Stream(ctx context.Context, req llm.CompletionRequest, onChunk func(string)) (llm.CompletionResponse, error) {
	if err := m.check(ctx); err != nil {
		return llm.CompletionResponse{}, m.note(err)
	}
	r, err := m.Client.Stream(ctx, req, onChunk)
	if err != nil {
		return r, m.note(err)
	}
	return r, m.note(m.record(ctx, r))
}
