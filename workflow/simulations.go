package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// MaxSimulationRuns caps runs per simulation in this release. A scripted
// model gives the same run N times, so more than a handful only checks
// determinism; the cap rises with model probes, where N runs mean something.
const MaxSimulationRuns = 20

// ErrInvalid is what a request the engine cannot run is (a scenario that does
// not validate, a definition that does not exist, too many runs). The API
// answers it with 400 and the message, which names the field.
var ErrInvalid = errors.New("workflow: invalid request")

// ErrQuota is returned when a tenant already has MaxActiveSimulations
// simulations queued or running. The API answers it with 429.
var ErrQuota = errors.New("workflow: too many active simulations")

// InvalidError is an ErrInvalid with its own message, so the caller reads
// "scenario: name: is required" and not a prefix before it.
type InvalidError struct{ Msg string }

func (e *InvalidError) Error() string        { return e.Msg }
func (e *InvalidError) Is(target error) bool { return target == ErrInvalid }

func invalidf(format string, args ...any) error {
	return &InvalidError{Msg: fmt.Sprintf(format, args...)}
}

// Simulation statuses, as stored.
const (
	SimQueued  = "queued"
	SimRunning = "running"
	SimDone    = "done"
	SimFailed  = "failed"
)

// SimulationRequest is what StartSimulation takes. Definition, when set, is a
// draft that is simulated in place of whatever the scenario names: the
// scenario file stays the same while a definition under review changes.
type SimulationRequest struct {
	Scenario   *scenario.Scenario
	Definition *Definition
	Runs       int
}

// SimulationRecord is a simulation as the API shows it. Result is set when
// the simulation is done.
type SimulationRecord struct {
	ID           string
	Status       string
	Scenario     string
	CreatedBy    string
	Failure      string
	Runs         int
	FinishedRuns int
	Passed       *int
	Definition   scenario.DefinitionRef
	CreatedAt    time.Time
	StartedAt    *time.Time
	FinishedAt   *time.Time
	Result       *scenario.Report
}

// definitionDoc is a Definition as stored in simulations.definition. The
// engine's own struct has no tags and may be renamed; a stored snapshot must
// not change meaning when it is.
type definitionDoc struct {
	ID                string          `json:"id"`
	Version           int             `json:"version"`
	Model             string          `json:"model"`
	SystemPrompt      string          `json:"system_prompt"`
	Packs             []string        `json:"packs"`
	AllowIrreversible []string        `json:"allow_irreversible"`
	Limits            Limits          `json:"limits"`
	Pricing           json.RawMessage `json:"pricing,omitempty"`
	Draft             bool            `json:"draft"`
}

func (d definitionDoc) definition() Definition {
	return Definition{ID: d.ID, Version: d.Version, Model: d.Model, SystemPrompt: d.SystemPrompt, Packs: d.Packs,
		AllowIrreversible: d.AllowIrreversible, Limits: d.Limits, Pricing: d.Pricing}
}

func docOf(d Definition, draft bool) definitionDoc {
	return definitionDoc{ID: d.ID, Version: d.Version, Model: d.Model, SystemPrompt: d.SystemPrompt, Packs: nonNil(d.Packs),
		AllowIrreversible: nonNil(d.AllowIrreversible), Limits: d.Limits, Pricing: d.Pricing, Draft: draft}
}

// draftID names a draft that gave no id. It is only a label in the report.
const draftID = "draft"

// ParseDraft reads an inline definition: the body of PUT /v1/definitions/{id}
// with an optional id. It is strict for the reason the scenario is: the author
// is often an assistant, and a field it misspelled must be an error, not a
// setting that quietly does nothing.
func ParseDraft(raw json.RawMessage) (Definition, error) {
	var in struct {
		ID                string          `json:"id"`
		Model             string          `json:"model"`
		SystemPrompt      string          `json:"system_prompt"`
		Packs             []string        `json:"packs"`
		AllowIrreversible []string        `json:"allow_irreversible"`
		Limits            Limits          `json:"limits"`
		Pricing           json.RawMessage `json:"pricing"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return Definition{}, invalidf("definition: %v", err)
	}
	if in.Model == "" {
		return Definition{}, invalidf("definition: model is required")
	}
	if _, err := parsePricing(in.Pricing); err != nil {
		return Definition{}, invalidf("definition: %v", err)
	}
	if in.ID == "" {
		in.ID = draftID
	}
	return Definition{ID: in.ID, Model: in.Model, SystemPrompt: in.SystemPrompt, Packs: in.Packs,
		AllowIrreversible: in.AllowIrreversible, Limits: in.Limits, Pricing: in.Pricing}, nil
}

// inlineDraft is def in the form a scenario's definition: key takes.
func inlineDraft(d Definition) (json.RawMessage, error) {
	b, err := json.Marshal(docOf(d, true))
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	delete(m, "version")
	delete(m, "draft")
	return json.Marshal(m)
}

// splitAgent reads "id" or "id@version".
func splitAgent(ref string) (string, int, error) {
	id, v, ok := strings.Cut(ref, "@")
	if !ok {
		return id, 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || id == "" {
		return "", 0, invalidf("agent: %q is not id or id@version", ref)
	}
	return id, n, nil
}

// errWorkflowSimulation is what a workflow is told until its simulation
// exists. The snapshot a simulation runs from has no room for a workflow's
// code, so running one would silently simulate something else.
const errWorkflowSimulation = "a workflow cannot be simulated yet"

// StartSimulation queues a simulation and returns it as queued. Everything the
// run depends on is read here, once: the definition (inline, or the stored
// version the scenario names) and the tenant's policy are copied into the row,
// so a definition published or a policy changed afterwards does not change
// what this simulation says. The job only runs; it decides nothing.
//
// A simulation writes to its own two tables and nowhere else: it makes no
// agent, step, approval, event or outbox row, so nothing is delivered and no
// webhook fires.
func (e *Engine) StartSimulation(ctx context.Context, tenantID string, actor Actor, req SimulationRequest) (SimulationRecord, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return SimulationRecord{}, err
	}
	if req.Scenario == nil {
		return SimulationRecord{}, invalidf("scenario is required")
	}
	if req.Runs < 0 || req.Runs > MaxSimulationRuns {
		return SimulationRecord{}, invalidf("runs must be between 1 and %d", MaxSimulationRuns)
	}
	runs := max(req.Runs, 1)

	// A copy: the draft below replaces fields, and the caller's scenario is
	// theirs.
	sc := *req.Scenario
	var def Definition
	if req.Definition != nil {
		// Held as a Definition and not pushed back through ParseDraft: the
		// stored form carries fields (version, draft) the scenario's inline
		// form refuses.
		if req.Definition.Kind == KindWorkflow {
			return SimulationRecord{}, invalidf("definition: %s", errWorkflowSimulation)
		}
		if def = *req.Definition; def.Model == "" {
			return SimulationRecord{}, invalidf("definition: model is required")
		}
		if _, err := parsePricing(def.Pricing); err != nil {
			return SimulationRecord{}, invalidf("definition: %v", err)
		}
		if def.ID == "" {
			def.ID = draftID
		}
		def.Version = 0
		// The stored scenario says what ran: Validate wants exactly one of
		// agent and definition, and the draft replaces the agent.
		inline, err := inlineDraft(def)
		if err != nil {
			return SimulationRecord{}, err
		}
		sc.Definition, sc.Agent = inline, ""
	}
	if err := sc.Validate(); err != nil {
		return SimulationRecord{}, invalidf("scenario: %v", err)
	}
	scJSON, err := json.Marshal(&sc)
	if err != nil {
		return SimulationRecord{}, err
	}

	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return SimulationRecord{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a committed tx makes this a no-op

	draft := len(sc.Definition) > 0
	switch {
	case req.Definition != nil:
	case draft:
		if def, err = ParseDraft(sc.Definition); err != nil {
			return SimulationRecord{}, err
		}
	default:
		id, version, err := splitAgent(sc.Agent)
		if err != nil {
			return SimulationRecord{}, err
		}
		if def, err = loadDefinition(ctx, tx, tenantID, id, version); errors.Is(err, ErrNotFound) {
			return SimulationRecord{}, invalidf("agent: no definition %q for this tenant", sc.Agent)
		} else if err != nil {
			return SimulationRecord{}, err
		}
	}
	// After every way a definition is resolved: the snapshot below keeps no
	// kind or code, so a workflow let through would run as an agent under an
	// agent's policy with a scripted model.
	if def.Kind == KindWorkflow {
		return SimulationRecord{}, invalidf("agent: %q is a workflow; %s", sc.Agent, errWorkflowSimulation)
	}
	// Refused here, as Simulate refuses it, because the engine ignores a pack
	// nobody provides: a typo would otherwise be a gap in a finished report.
	if err := checkPacks(e.opts, def.Packs); err != nil {
		return SimulationRecord{}, invalidf("definition: %v", err)
	}
	defJSON, err := json.Marshal(docOf(def, draft))
	if err != nil {
		return SimulationRecord{}, err
	}

	var policy string
	if err := tx.QueryRow(ctx, `SELECT policy::text FROM tenants WHERE id = $1`, tenantID).Scan(&policy); errors.Is(err, pgx.ErrNoRows) {
		return SimulationRecord{}, ErrNotFound
	} else if err != nil {
		return SimulationRecord{}, err
	}
	if _, err := parseTenantPolicy(json.RawMessage(policy)); err != nil {
		return SimulationRecord{}, err
	}

	// The count and the insert are one decision: without the lock two POSTs
	// both see room for the last slot.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "simulations/"+tenantID); err != nil {
		return SimulationRecord{}, err
	}
	var active int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM simulations WHERE tenant_id = $1 AND status IN ('queued', 'running')`, tenantID).Scan(&active); err != nil {
		return SimulationRecord{}, err
	}
	if active >= e.opts.MaxActiveSimulations {
		return SimulationRecord{}, fmt.Errorf("%w: this tenant already has %d queued or running; wait for one to finish", ErrQuota, active)
	}

	var id string
	if err := tx.QueryRow(ctx,
		`INSERT INTO simulations (tenant_id, created_by, scenario, definition, policy, runs, status)
		 VALUES ($1, $2, $3::json, $4::json, $5::json, $6, 'queued') RETURNING id::text`,
		tenantID, actor.Name, string(scJSON), string(defJSON), policy, runs).Scan(&id); err != nil {
		return SimulationRecord{}, fmt.Errorf("workflow: insert simulation: %w", err)
	}
	// Jobs in the same transaction as the row: a row without jobs would sit
	// queued forever, jobs without a row would find nothing to run.
	for run := 1; run <= runs; run++ {
		if _, err := e.river.InsertTx(ctx, tx, SimulationRunArgs{SimulationID: id, Run: run}, nil); err != nil {
			return SimulationRecord{}, fmt.Errorf("workflow: enqueue simulation run: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return SimulationRecord{}, err
	}
	return e.Simulation(ctx, tenantID, id)
}

const simCols = `s.id::text, s.status, s.scenario->>'name', s.created_by, coalesce(s.failure, ''), s.runs,
	(SELECT count(*) FROM simulation_runs r WHERE r.simulation_id = s.id),
	s.passed, s.definition->>'id', (s.definition->>'version')::int, (s.definition->>'draft')::boolean,
	s.created_at, s.started_at, s.finished_at`

func scanSimulation(row pgx.Row) (SimulationRecord, error) {
	var r SimulationRecord
	err := row.Scan(&r.ID, &r.Status, &r.Scenario, &r.CreatedBy, &r.Failure, &r.Runs, &r.FinishedRuns, &r.Passed,
		&r.Definition.ID, &r.Definition.Version, &r.Definition.Draft, &r.CreatedAt, &r.StartedAt, &r.FinishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return SimulationRecord{}, ErrNotFound
	}
	return r, err
}

// Simulation returns a simulation of the tenant, with its report once done. A
// simulation of another tenant is ErrNotFound, as an agent of another tenant
// is: its existence is not the caller's to know.
func (e *Engine) Simulation(ctx context.Context, tenantID, id string) (SimulationRecord, error) {
	if err := notFoundIfNotUUID(tenantID, id); err != nil {
		return SimulationRecord{}, err
	}
	rec, err := scanSimulation(e.pool.QueryRow(ctx,
		`SELECT `+simCols+` FROM simulations s WHERE s.id = $1 AND s.tenant_id = $2`, id, tenantID))
	if err != nil {
		return SimulationRecord{}, err
	}
	if rec.Status != SimDone {
		return rec, nil
	}
	rows, err := e.pool.Query(ctx, `SELECT report::text FROM simulation_runs WHERE simulation_id = $1 ORDER BY run`, id)
	if err != nil {
		return SimulationRecord{}, err
	}
	defer rows.Close()
	var results []scenario.Result
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return SimulationRecord{}, err
		}
		var res scenario.Result
		if err := json.Unmarshal([]byte(raw), &res); err != nil {
			return SimulationRecord{}, fmt.Errorf("workflow: simulation %s has an unreadable run: %w", id, err)
		}
		results = append(results, res)
	}
	if err := rows.Err(); err != nil {
		return SimulationRecord{}, err
	}
	rec.Result = scenario.NewReport(rec.Scenario, rec.Definition, results)
	return rec, nil
}

// Simulations lists the tenant's simulations, newest first, without reports:
// a list of twenty reports is not a list.
func (e *Engine) Simulations(ctx context.Context, tenantID string, limit int) ([]SimulationRecord, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := e.pool.Query(ctx,
		`SELECT `+simCols+` FROM simulations s WHERE s.tenant_id = $1 ORDER BY s.created_at DESC, s.id LIMIT $2`, tenantID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SimulationRecord{}
	for rows.Next() {
		r, err := scanSimulation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
