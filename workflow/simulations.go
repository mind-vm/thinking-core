package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
	// Probe is set for a model probe: how many passes it needs, and, once it
	// is done, its verdict.
	Probe *ProbeState
}

// ProbeState is the part of a probe's record the list shows without a report.
type ProbeState struct {
	Required int
	// Verdict is scenario.ProbeMet, ProbeMissed or ProbeIncomplete, empty
	// until the probe is done.
	Verdict string
}

// definitionDoc is a Definition as stored in simulations.definition. The
// engine's own struct has no tags and may be renamed; a stored snapshot must
// not change meaning when it is.
type definitionDoc struct {
	ID      string `json:"id"`
	Version int    `json:"version"`
	// Kind, Description, Code and Agents are a workflow's, and absent from an
	// agent's snapshot, which is therefore the one it always was.
	Kind              string          `json:"kind,omitempty"`
	Description       string          `json:"description,omitempty"`
	Code              string          `json:"code,omitempty"`
	Language          string          `json:"language,omitempty"`
	Agents            map[string]int  `json:"agents,omitempty"`
	Model             string          `json:"model"`
	SystemPrompt      string          `json:"system_prompt"`
	Packs             []string        `json:"packs"`
	AllowIrreversible []string        `json:"allow_irreversible"`
	Limits            Limits          `json:"limits"`
	Pricing           json.RawMessage `json:"pricing,omitempty"`
	OutputSchema      json.RawMessage `json:"output_schema,omitempty"`
	Draft             bool            `json:"draft"`
}

// simSnapshot is simulations.definition for a workflow: the workflow, and the
// agent definitions it may call by name, as pinned when the simulation was
// queued, so that publishing a new version of an agent afterwards does not
// change what this simulation says. An agent simulation keeps the flat
// definitionDoc it always stored.
type simSnapshot struct {
	Workflow *definitionDoc           `json:"workflow"`
	Agents   map[string]definitionDoc `json:"agents"`
}

// snapshotJSON is what StartSimulation stores for def and the agents it names.
func snapshotJSON(d Definition, draft bool, agents map[string]Definition) ([]byte, error) {
	if d.Kind != KindWorkflow {
		return json.Marshal(docOf(d, draft))
	}
	doc := docOf(d, draft)
	docs := make(map[string]definitionDoc, len(agents))
	for n, a := range agents {
		docs[n] = docOf(a, false)
	}
	return json.Marshal(simSnapshot{Workflow: &doc, Agents: docs})
}

// readSnapshot is snapshotJSON's inverse, for either shape.
func readSnapshot(raw string) (definitionDoc, map[string]Definition, error) {
	var snap simSnapshot
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		return definitionDoc{}, nil, err
	}
	if snap.Workflow != nil {
		agents := make(map[string]Definition, len(snap.Agents))
		for n, a := range snap.Agents {
			agents[n] = a.definition()
		}
		return *snap.Workflow, agents, nil
	}
	var doc definitionDoc
	err := json.Unmarshal([]byte(raw), &doc)
	return doc, nil, err
}

// simAgentDefs reads the definitions a workflow's agent() may start, at the
// versions it pins (0 is the latest, for a draft that pins nothing). One that
// does not exist is refused now, as the engine would refuse to start it.
func simAgentDefs(ctx context.Context, tx pgx.Tx, tenantID string, def Definition) (map[string]Definition, error) {
	out := make(map[string]Definition, len(def.Agents))
	for name, version := range def.Agents {
		a, err := loadDefinition(ctx, tx, tenantID, name, version)
		if errors.Is(err, ErrNotFound) {
			return nil, invalidf("definition %s: it declares agent %q, which is not a definition of this tenant; publish it first", def.ID, name)
		}
		if err != nil {
			return nil, err
		}
		if a.Kind == KindWorkflow {
			return nil, invalidf("definition %s: agent %q is a workflow; a workflow can call only agents", def.ID, name)
		}
		out[name] = a
	}
	return out, nil
}

func (d definitionDoc) definition() Definition {
	return Definition{ID: d.ID, Version: d.Version, Kind: d.Kind, Description: d.Description, Code: d.Code, Language: d.Language, Agents: d.Agents, Model: d.Model, SystemPrompt: d.SystemPrompt, Packs: d.Packs,
		AllowIrreversible: d.AllowIrreversible, Limits: d.Limits, Pricing: d.Pricing, OutputSchema: d.OutputSchema}
}

func docOf(d Definition, draft bool) definitionDoc {
	if d.Kind == KindAgent {
		d.Kind = "" // an agent's snapshot is the one it always was
	}
	return definitionDoc{ID: d.ID, Version: d.Version, Kind: d.Kind, Description: d.Description, Code: d.Code, Language: d.Language, Agents: d.Agents, Model: d.Model, SystemPrompt: d.SystemPrompt, Packs: nonNil(d.Packs),
		AllowIrreversible: nonNil(d.AllowIrreversible), Limits: d.Limits, Pricing: d.Pricing, OutputSchema: d.OutputSchema, Draft: draft}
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
		Kind              string          `json:"kind"`
		Description       string          `json:"description"`
		Code              string          `json:"code"`
		Language          string          `json:"language"`
		Agents            []string        `json:"agents"`
		Model             string          `json:"model"`
		SystemPrompt      string          `json:"system_prompt"`
		Packs             []string        `json:"packs"`
		AllowIrreversible []string        `json:"allow_irreversible"`
		Limits            Limits          `json:"limits"`
		Pricing           json.RawMessage `json:"pricing"`
		OutputSchema      json.RawMessage `json:"output_schema"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return Definition{}, invalidf("definition: %v", err)
	}
	switch in.Kind {
	case "", KindAgent:
		if in.Model == "" {
			return Definition{}, invalidf("definition: model is required")
		}
		if in.Code != "" || len(in.Agents) > 0 {
			return Definition{}, invalidf("definition: code and agents belong to a workflow; set kind to %q", KindWorkflow)
		}
		if in.Language != "" {
			return Definition{}, invalidf("definition: language belongs to a workflow; set kind to %q", KindWorkflow)
		}
	case KindWorkflow:
	default:
		return Definition{}, invalidf("definition: kind must be %q or %q, not %q", KindAgent, KindWorkflow, in.Kind)
	}
	if _, err := parsePricing(in.Pricing); err != nil {
		return Definition{}, invalidf("definition: %v", err)
	}
	if len(in.OutputSchema) > 0 && string(in.OutputSchema) != "null" {
		if in.Kind == KindWorkflow {
			return Definition{}, invalidf("definition: output_schema belongs to an agent")
		}
		if err := CheckOutputSchema(in.OutputSchema); err != nil {
			return Definition{}, invalidf("definition: %v", err)
		}
	} else {
		in.OutputSchema = nil
	}
	if in.ID == "" {
		in.ID = draftID
	}
	pins, err := ParseAgentRefs(in.Agents)
	if err != nil {
		return Definition{}, invalidf("definition: %v", err)
	}
	if in.Kind == KindWorkflow {
		return Definition{ID: in.ID, Kind: KindWorkflow, Description: in.Description, Code: in.Code, Language: in.Language, Agents: pins, Model: in.Model,
			SystemPrompt: in.SystemPrompt, Packs: in.Packs, AllowIrreversible: in.AllowIrreversible, Limits: in.Limits, Pricing: in.Pricing}, nil
	}
	return Definition{ID: in.ID, Model: in.Model, SystemPrompt: in.SystemPrompt, Packs: in.Packs,
		AllowIrreversible: in.AllowIrreversible, Limits: in.Limits, Pricing: in.Pricing, OutputSchema: in.OutputSchema}, nil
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
	if len(d.Agents) > 0 {
		// The inline form lists agents as `name` or `name@v`, as a definition
		// file does; the stored doc's map is not that form.
		refs := make([]string, 0, len(d.Agents))
		for n, v := range d.Agents {
			if v > 0 {
				n += "@" + strconv.Itoa(v)
			}
			refs = append(refs, n)
		}
		slices.Sort(refs)
		if m["agents"], err = json.Marshal(refs); err != nil {
			return nil, err
		}
	}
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
	probe := req.Scenario.Probe
	runs := max(req.Runs, 1)
	if probe != nil {
		// The file is the threshold's one source, as offline: a request that
		// asked for another count would be met or missed by a different N.
		if req.Runs != 0 && req.Runs != probe.Runs {
			return SimulationRecord{}, invalidf("runs: the scenario's probe asks for %d runs and the request for %d; leave runs out", probe.Runs, req.Runs)
		}
		runs = probe.Runs
		if runs < 1 || runs > scenario.MaxProbeRuns {
			return SimulationRecord{}, invalidf("scenario: probe: runs must be between 1 and %d", scenario.MaxProbeRuns)
		}
	} else if req.Runs < 0 || req.Runs > MaxSimulationRuns {
		return SimulationRecord{}, invalidf("runs must be between 1 and %d", MaxSimulationRuns)
	}

	if req.Scenario.Replay != nil {
		return SimulationRecord{}, invalidf("scenario: replay: a replay answers from an ended instance's record; start it with POST /v1/replays or `workflow replay`")
	}
	if req.Scenario.Shadow != nil {
		// A shadow run reads production and spends the tenant's model budget;
		// it has its own route, role and budget, so a scenario run through
		// this one must not become one by carrying a block.
		return SimulationRecord{}, invalidf("scenario: shadow: a shadow run reads production systems; start it with POST /v1/shadow-runs")
	}
	if probe != nil {
		// In the engine and not only in the API: a probe spends the tenant's
		// money, and a second front door (MCP, a host's own) must not be the
		// way around the role. The assistant's actor is refused even when it
		// holds the role, because it never spends a probe budget.
		if strings.HasPrefix(actor.Name, agentActorPrefix) {
			return SimulationRecord{}, fmt.Errorf("%w: a model probe spends the tenant's money, and the assistant never starts one", ErrForbidden)
		}
		if !actor.Admin && !slices.Contains(actor.Roles, simulatorRole) {
			return SimulationRecord{}, fmt.Errorf("%w: a model probe needs the tenant token or the %s role", ErrForbidden, simulatorRole)
		}
		// A draft names its own pricing, and the probe budget is counted in that
		// pricing: a simulator could price it at a micro and spend the operator's
		// key at the real rate. Children are always the tenant's published, pinned
		// agents (simAgentDefs), so only the top-level draft needs this.
		if (req.Definition != nil || len(req.Scenario.Definition) > 0) && !actor.Admin {
			return SimulationRecord{}, fmt.Errorf("%w: a server-side probe of a draft needs the tenant token: the draft sets its own pricing, which the probe budget is counted in; probe a published version, or run it locally with `workflow simulate --probe`", ErrForbidden)
		}
	}
	if req.Scenario.Case != nil {
		// Refused for everyone, admin and replay included: the stored report
		// is read through Simulation(), which takes no actor, so any
		// simulator could read the production answers the run put into it.
		// The person who holds the file runs it with `workflow simulate`, or
		// replays the instance. Whoever deletes the block gets past this; it
		// is an accident guard, not a boundary.
		return SimulationRecord{}, fmt.Errorf("%w: scenario: case: this scenario was exported from production (instance %s); run it locally with `workflow simulate`, or replay the instance", ErrForbidden, req.Scenario.Case.Instance)
	}
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return SimulationRecord{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a committed tx makes this a no-op

	prep, err := e.prepareSim(ctx, tx, tenantID, req.Scenario, req.Definition, false)
	if err != nil {
		return SimulationRecord{}, err
	}
	scJSON, defJSON := prep.scenarioJSON, prep.definitionJSON

	var passRequired *int
	if probe != nil {
		var budget *int64
		if err := tx.QueryRow(ctx, `SELECT probe_budget_micros_month FROM tenants WHERE id = $1`, tenantID).Scan(&budget); errors.Is(err, pgx.ErrNoRows) {
			return SimulationRecord{}, ErrNotFound
		} else if err != nil {
			return SimulationRecord{}, err
		}
		if budget == nil {
			return SimulationRecord{}, invalidf("this tenant has no probe budget: set tenants.probe_budget_micros_month (workflow tenant probe-budget) before a model probe may spend on a real model")
		}
		// Pricing for the definition and every child that may run for real: an
		// unpriced one cannot be metered, and would be the one call the
		// ledger does not count.
		if err := checkProbeDefinition(SimulationInput{Scenario: &prep.sc, Definition: prep.def, Agents: prep.agents}); err != nil {
			return SimulationRecord{}, invalidf("%v", err)
		}
		req := probe.Required()
		passRequired = &req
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
		`INSERT INTO simulations (tenant_id, created_by, scenario, definition, policy, runs, status, pass_required)
		 VALUES ($1, $2, $3::json, $4::json, $5::json, $6, 'queued', $7) RETURNING id::text`,
		tenantID, actor.Name, string(scJSON), string(defJSON), policy, runs, passRequired).Scan(&id); err != nil {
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

// preparedSim is a scenario and the definition it runs, resolved and checked,
// in the form both kinds of simulation store them.
type preparedSim struct {
	scenarioJSON   []byte
	definitionJSON []byte
	sc             scenario.Scenario
	def            Definition
	agents         map[string]Definition
}

// prepareSim is everything a simulation (of either kind) needs settled before
// it is queued: the definition resolved, the scenario valid for it and the
// packs real. Shared so a shadow run cannot be accepted on weaker checks than
// a simulation. sourced says the input will come from real instances, so the
// scenario need not carry one.
func (e *Engine) prepareSim(ctx context.Context, tx pgx.Tx, tenantID string, in *scenario.Scenario, given *Definition, sourced bool) (preparedSim, error) {
	// A copy: the draft below replaces fields, and the caller's scenario is
	// theirs.
	sc := *in
	var def Definition
	if given != nil {
		// Held as a Definition and not pushed back through ParseDraft: the
		// stored form carries fields (version, draft) the scenario's inline
		// form refuses.
		def = *given
		if def.Kind != KindWorkflow && def.Model == "" {
			return preparedSim{}, invalidf("definition: model is required")
		}
		if _, err := parsePricing(def.Pricing); err != nil {
			return preparedSim{}, invalidf("definition: %v", err)
		}
		if def.ID == "" {
			def.ID = draftID
		}
		def.Version = 0
		// The stored scenario says what ran: Validate wants exactly one of
		// agent and definition, and the draft replaces the agent.
		inline, err := inlineDraft(def)
		if err != nil {
			return preparedSim{}, err
		}
		sc.Definition, sc.Agent, sc.Workflow = inline, "", ""
	}
	if sourced && len(sc.Input) == 0 && sc.Replay == nil {
		// Validate wants an input, and a shadow run's comes from the real
		// instances it replays; each run overwrites this one.
		sc.Input = json.RawMessage(`"(replayed from a real instance)"`)
		if sc.IsWorkflow() {
			sc.Input = json.RawMessage(`null`)
		}
	}
	if err := sc.Validate(); err != nil {
		return preparedSim{}, invalidf("scenario: %v", err)
	}
	scJSON, err := json.Marshal(&sc)
	if err != nil {
		return preparedSim{}, err
	}

	draft := len(sc.Definition) > 0
	switch {
	case given != nil:
	case draft:
		if def, err = ParseDraft(sc.Definition); err != nil {
			return preparedSim{}, err
		}
	default:
		ref, field := sc.Agent, "agent"
		if sc.Workflow != "" {
			ref, field = sc.Workflow, "workflow"
		}
		id, version, err := splitAgent(ref)
		if err != nil {
			return preparedSim{}, err
		}
		if def, err = loadDefinition(ctx, tx, tenantID, id, version); errors.Is(err, ErrNotFound) {
			return preparedSim{}, invalidf("%s: no definition %q for this tenant", field, ref)
		} else if err != nil {
			return preparedSim{}, err
		}
	}
	// After every way a definition is resolved. The scenario's kind must match
	// what it resolved to: a workflow run as an agent would use an agent's
	// policy with a scripted model, and the reverse would ask no model at all.
	if wf := def.Kind == KindWorkflow; wf != sc.IsWorkflow() {
		return preparedSim{}, invalidf("scenario %q runs a %s, but %s is a %s; use %s: for it",
			sc.Name, kindName(sc.IsWorkflow()), def.ID, kindName(wf), kindName(wf))
	}
	if def.Kind == KindWorkflow {
		// What publishing checks: a script that could never run is refused
		// with its reason, not queued to fail in a worker.
		if err := CheckDefinitionWith(e.opts, def); err != nil {
			return preparedSim{}, invalidf("definition %s: %v", def.ID, err)
		}
	}
	// Refused here, as Simulate refuses it, because the engine ignores a pack
	// nobody provides: a typo would otherwise be a gap in a finished report.
	if err := checkPacks(e.opts, def.Packs); err != nil {
		return preparedSim{}, invalidf("definition: %v", err)
	}
	if err := checkAuthoringPacks(def); err != nil {
		return preparedSim{}, invalidf("definition: %v", err)
	}
	var agentDefs map[string]Definition
	if def.Kind == KindWorkflow {
		if agentDefs, err = simAgentDefs(ctx, tx, tenantID, def); err != nil {
			return preparedSim{}, err
		}
		// Refused here for the reason Simulate refuses it: a scenario that
		// names an agent the workflow does not declare would not fail in the
		// worker, it would be a gap in a finished report.
		if err := checkSimAgents(&sc, def, agentDefs); err != nil {
			return preparedSim{}, invalidf("scenario: %v", err)
		}
	}
	defJSON, err := snapshotJSON(def, draft, agentDefs)
	if err != nil {
		return preparedSim{}, err
	}
	return preparedSim{scenarioJSON: scJSON, definitionJSON: defJSON, sc: sc, def: def, agents: agentDefs}, nil
}

const simBaseCols = `s.id::text, s.status, s.scenario->>'name', s.created_by, coalesce(s.failure, ''), s.runs,
	(SELECT count(*) FROM simulation_runs r WHERE r.simulation_id = s.id),
	s.passed, coalesce(s.definition->'workflow'->>'id', s.definition->>'id'),
	coalesce(s.definition->'workflow'->>'version', s.definition->>'version')::int,
	coalesce(s.definition->'workflow'->>'draft', s.definition->>'draft')::boolean,
	s.created_at, s.started_at, s.finished_at`

// simCols is simBaseCols plus what only a scenario simulation has. The shadow
// and replay queries build on the base, and scan their own tails.
const simCols = simBaseCols + `, s.pass_required`

func scanSimulation(row pgx.Row) (SimulationRecord, error) {
	var r SimulationRecord
	var required *int
	err := row.Scan(&r.ID, &r.Status, &r.Scenario, &r.CreatedBy, &r.Failure, &r.Runs, &r.FinishedRuns, &r.Passed,
		&r.Definition.ID, &r.Definition.Version, &r.Definition.Draft, &r.CreatedAt, &r.StartedAt, &r.FinishedAt, &required)
	if errors.Is(err, pgx.ErrNoRows) {
		return SimulationRecord{}, ErrNotFound
	}
	if required != nil {
		r.Probe = &ProbeState{Required: *required}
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
	// Kind scenario only: a shadow report holds production data and belongs to
	// the shadow role, so to a simulator it does not exist. This is the one
	// read every route (the report, the coverage) goes through.
	rec, err := scanSimulation(e.pool.QueryRow(ctx,
		`SELECT `+simCols+` FROM simulations s WHERE s.id = $1 AND s.tenant_id = $2 AND s.kind = 'scenario'`, id, tenantID))
	if err != nil {
		return SimulationRecord{}, err
	}
	err = e.loadReport(ctx, &rec)
	return rec, err
}

// loadReport sets the report of a finished simulation from its runs.
func (e *Engine) loadReport(ctx context.Context, rec *SimulationRecord) error {
	if rec.Status != SimDone {
		return nil
	}
	id := rec.ID
	rows, err := e.pool.Query(ctx, `SELECT report::text FROM simulation_runs WHERE simulation_id = $1 ORDER BY run`, id)
	if err != nil {
		return err
	}
	defer rows.Close()
	var results []scenario.Result
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		var res scenario.Result
		if err := json.Unmarshal([]byte(raw), &res); err != nil {
			return fmt.Errorf("workflow: simulation %s has an unreadable run: %w", id, err)
		}
		results = append(results, res)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if rec.Probe == nil {
		rec.Result = scenario.NewReport(rec.Scenario, rec.Definition, results)
		return nil
	}
	// A probe's report carries its verdict, computed from the threshold the row
	// stored and the model the definition names: both are in the snapshot, and
	// neither is read from a file that may have been edited since.
	var scJSON, defJSON string
	if err := e.pool.QueryRow(ctx, `SELECT scenario::text, definition::text FROM simulations WHERE id = $1`, id).Scan(&scJSON, &defJSON); err != nil {
		return err
	}
	sc, err := scenario.Parse([]byte(scJSON))
	if err != nil {
		return fmt.Errorf("workflow: simulation %s: stored scenario: %w", id, err)
	}
	doc, agents, err := readSnapshot(defJSON)
	if err != nil {
		return fmt.Errorf("workflow: simulation %s: stored definition: %w", id, err)
	}
	rec.Result = scenario.NewProbeReport(rec.Scenario, rec.Definition, results, sc.Probe,
		probeModel(SimulationInput{Scenario: sc, Definition: doc.definition(), Agents: agents}))
	rec.Probe.Verdict = rec.Result.Summary.Probe.Verdict
	return nil
}

// probeVerdict is the verdict of a finished probe from the rows alone, for a
// list that loads no report. It must agree with scenario.NewProbeReport: a run
// in error is what makes a miss incomplete.
func (e *Engine) probeVerdict(ctx context.Context, rec *SimulationRecord) error {
	if rec.Probe == nil || rec.Status != SimDone || rec.Passed == nil {
		return nil
	}
	var errored int
	if err := e.pool.QueryRow(ctx,
		`SELECT count(*) FROM simulation_runs WHERE simulation_id = $1 AND report->>'status' = $2`, rec.ID, scenario.StatusError).Scan(&errored); err != nil {
		return err
	}
	switch {
	case *rec.Passed >= rec.Probe.Required:
		rec.Probe.Verdict = scenario.ProbeMet
	case errored > 0:
		rec.Probe.Verdict = scenario.ProbeIncomplete
	default:
		rec.Probe.Verdict = scenario.ProbeMissed
	}
	return nil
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
		`SELECT `+simCols+` FROM simulations s WHERE s.tenant_id = $1 AND s.kind = 'scenario' ORDER BY s.created_at DESC, s.id LIMIT $2`, tenantID, limit)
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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for i := range out {
		if err := e.probeVerdict(ctx, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}
