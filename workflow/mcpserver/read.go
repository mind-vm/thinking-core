package mcpserver

import (
	"context"
	"regexp"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mind-vm/thinking-core/workflow"
)

// maxList caps a list the model asks for; the engine pages at its own size.
const maxList = 200

// failureClip bounds the failure text a simulation summary carries. The full
// report holds transcripts and world state; a summary is for deciding what to
// look at next.
const failureClip = 300

// uuidRe guards the engine reads that hand an id to a uuid column without
// checking it: Postgres would answer a malformed one with an error, and that
// must read as "not found", as it does in the HTTP API.
var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func readTools() []tool {
	reg := func(name, desc string, install func(s *server, srv *sdk.Server, t tool)) tool {
		return tool{name: name, tier: TierRead, description: desc, readOnly: true, install: install}
	}
	return []tool{
		reg("definitions_list", "List the tenant's definitions: id, kind, latest version, all version numbers, whether the latest is retired and whether its watch is open. Reads no code.",
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.definitionsList) }),
		reg("definition_get", "Read one version of a definition: its code, agents, packs and schemas. Omit version for the latest.",
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.definitionGet) }),
		reg("diagram", "The diagram of a workflow version as FlowJSON, Mermaid text or the Blueprint (the same code with its data flow and editable values). Omit version for the latest.",
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.diagram) }),
		reg("instances_list", "List instances, newest first, without their contents (no output, failure text or business key). Filter by definition, status and origin (api, cron, webhook, child, mcp, unknown).",
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.instancesList) }),
		reg("instance_get", "Read one instance's state without its contents: status, stage, what it waits for, origin and who started it.",
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.instanceGet) }),
		reg("instance_counts", "How many instances there are by status and by origin, optionally for one definition.",
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.instanceCounts) }),
		reg("flow_state", "Where a workflow instance is on its diagram: each node's status and the edges that have one.",
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.flowState) }),
		reg("triggers", "A definition's cron triggers with their next fire time and last runs.",
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.triggers) }),
		reg("simulations_list", "List recent simulations, newest first, without reports. Needs the simulator role.",
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.simulationsList) }),
		reg("simulation_get", "A simulation's status and counts, with each run's pass or fail and a clipped failure text. Not the full report. Needs the simulator role.",
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.simulationGet) }),
		reg("simulation_coverage", "What finished simulations covered of their workflow's diagram: one id, or several (ids) of the same snapshot merged. Needs the simulator role.",
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.simulationCoverage) }),
	}
}

type none struct{}

type idArgs struct {
	ID string `json:"id" jsonschema:"the instance or simulation id"`
}

type defArgs struct {
	ID      string `json:"id" jsonschema:"the definition id"`
	Version int    `json:"version,omitempty" jsonschema:"a version number; omit for the latest"`
}

func (s *server) definitionsList(ctx context.Context, c caller, _ none) (any, error) {
	list, err := s.eng.Definitions(ctx, c.tenant)
	if err != nil {
		return nil, err
	}
	return map[string]any{"definitions": list}, nil
}

func (s *server) definitionGet(ctx context.Context, c caller, in defArgs) (any, error) {
	d, err := s.eng.GetDefinition(ctx, c.tenant, in.ID, in.Version)
	if err != nil {
		return nil, err
	}
	agents := d.Agents
	if agents == nil {
		agents = map[string]int{}
	}
	language := d.Language
	if language == "" && d.Kind == workflow.KindWorkflow {
		language = workflow.LanguageJavaScript
	}
	return map[string]any{
		"language": language,
		"id":       d.ID, "version": d.Version, "kind": d.Kind, "description": d.Description,
		"code": d.Code, "code_hash": d.CodeHash, "agents": agents, "model": d.Model,
		"system_prompt": d.SystemPrompt, "packs": nonNil(d.Packs), "signals": nonNil(d.Signals),
		"output_schema": d.OutputSchema, "created_at": d.CreatedAt, "retired": d.RetiredAt != nil,
	}, nil
}

type diagramArgs struct {
	ID      string `json:"id" jsonschema:"the workflow's id"`
	Version int    `json:"version,omitempty" jsonschema:"a version number; omit for the latest"`
	Format  string `json:"format,omitempty" jsonschema:"flowjson (default), mermaid or blueprint"`
}

func (s *server) diagram(ctx context.Context, c caller, in diagramArgs) (any, error) {
	switch in.Format {
	case "", "flowjson":
		env, err := s.eng.Diagram(ctx, c.tenant, in.ID, in.Version)
		if err != nil {
			return nil, err
		}
		return map[string]any{"format": "flowjson", "diagram": env}, nil
	case "mermaid":
		m, err := s.eng.DiagramMermaid(ctx, c.tenant, in.ID, in.Version)
		if err != nil {
			return nil, err
		}
		return map[string]any{"format": "mermaid", "diagram": m}, nil
	case "blueprint":
		env, err := s.eng.Blueprint(ctx, c.tenant, in.ID, in.Version)
		if err != nil {
			return nil, err
		}
		return map[string]any{"format": "blueprint", "diagram": env}, nil
	}
	return nil, clientError("format must be flowjson, mermaid or blueprint")
}

// instanceView is the whole of an instance this tier shows. It is an
// allow-list: the engine's Agent also holds the output, the failure text, the
// suspension, the business key and the budget, and each of those can carry
// what a customer or a model wrote. They belong to the contents tier.
type instanceView struct {
	ID                string    `json:"id"`
	Definition        string    `json:"definition"`
	DefinitionVersion int       `json:"definition_version"`
	Kind              string    `json:"kind"`
	Status            string    `json:"status"`
	Stage             string    `json:"stage"`
	WaitingReason     string    `json:"waiting_reason"`
	Watched           bool      `json:"watched"`
	ParentID          string    `json:"parent_id"`
	Origin            string    `json:"origin"`
	OriginRef         string    `json:"origin_ref"`
	StartedBy         string    `json:"started_by"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

func viewOf(a workflow.Agent) instanceView {
	origin := a.Origin
	if origin == "" {
		origin = workflow.OriginUnknown
	}
	return instanceView{ID: a.ID, Definition: a.DefinitionID, DefinitionVersion: a.DefinitionVersion, Kind: a.Kind,
		Status: string(a.Status), Stage: a.Stage, WaitingReason: a.WaitingReason, Watched: a.Watched, ParentID: a.ParentID,
		Origin: origin, OriginRef: a.OriginRef, StartedBy: a.StartedBy, CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt}
}

type listArgs struct {
	Definition string `json:"definition,omitempty" jsonschema:"only instances of this definition"`
	Status     string `json:"status,omitempty" jsonschema:"created, running, waiting, sleeping, paused, completed, failed or killed"`
	Origin     string `json:"origin,omitempty" jsonschema:"api, cron, webhook, child, mcp or unknown"`
	Limit      int    `json:"limit,omitempty" jsonschema:"at most this many, up to 200; default 50"`
}

func (s *server) instancesList(ctx context.Context, c caller, in listArgs) (any, error) {
	switch workflow.Status(in.Status) {
	case "", workflow.StatusCreated, workflow.StatusRunning, workflow.StatusWaiting, workflow.StatusSleeping,
		workflow.StatusPaused, workflow.StatusCompleted, workflow.StatusFailed, workflow.StatusKilled:
	default:
		return nil, clientError("unknown status " + in.Status)
	}
	list, err := s.eng.ListAgents(ctx, c.tenant, workflow.AgentFilter{Status: workflow.Status(in.Status), Origin: in.Origin, Definition: in.Definition})
	if err != nil {
		return nil, err
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, maxList)
	out := []instanceView{}
	for _, a := range list {
		if len(out) == limit {
			break
		}
		out = append(out, viewOf(a))
	}
	return map[string]any{"instances": out}, nil
}

func (s *server) instanceGet(ctx context.Context, c caller, in idArgs) (any, error) {
	if !uuidRe.MatchString(in.ID) {
		return nil, workflow.ErrNotFound
	}
	a, err := s.eng.Get(ctx, c.tenant, in.ID)
	if err != nil {
		return nil, err
	}
	return viewOf(a), nil
}

type countArgs struct {
	Definition string `json:"definition,omitempty" jsonschema:"count only this definition's instances"`
}

func (s *server) instanceCounts(ctx context.Context, c caller, in countArgs) (any, error) {
	n, err := s.eng.AgentCounts(ctx, c.tenant, in.Definition)
	if err != nil {
		return nil, err
	}
	return map[string]any{"by_status": n.ByStatus, "by_origin": n.ByOrigin}, nil
}

func (s *server) flowState(ctx context.Context, c caller, in idArgs) (any, error) {
	if !uuidRe.MatchString(in.ID) {
		return nil, workflow.ErrNotFound
	}
	st, err := s.eng.FlowState(ctx, c.tenant, in.ID)
	if err != nil {
		return nil, err
	}
	// Node statuses carry a message that can quote the failure text; this tier
	// shows the picture, not the text.
	nodes := map[string]any{}
	for id, n := range st.Nodes {
		nodes[id] = map[string]any{"status": n.Status, "badge": n.Badge}
	}
	return map[string]any{"code_hash": st.CodeHash, "nodes": nodes, "edges": st.Edges}, nil
}

type triggersArgs struct {
	Definition string `json:"definition" jsonschema:"the workflow's id"`
}

func (s *server) triggers(ctx context.Context, c caller, in triggersArgs) (any, error) {
	list, err := s.eng.Triggers(ctx, c.tenant, in.Definition)
	if err != nil {
		return nil, err
	}
	return map[string]any{"triggers": list}, nil
}

type simulationLine struct {
	ID           string    `json:"id"`
	Status       string    `json:"status"`
	Scenario     string    `json:"scenario"`
	CreatedBy    string    `json:"created_by"`
	Definition   string    `json:"definition"`
	Version      int       `json:"definition_version"`
	Draft        bool      `json:"draft"`
	Runs         int       `json:"runs"`
	FinishedRuns int       `json:"finished_runs"`
	Passed       *int      `json:"passed,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

func lineOf(r workflow.SimulationRecord) simulationLine {
	return simulationLine{ID: r.ID, Status: r.Status, Scenario: r.Scenario, CreatedBy: r.CreatedBy, Definition: r.Definition.ID,
		Version: r.Definition.Version, Draft: r.Definition.Draft, Runs: r.Runs, FinishedRuns: r.FinishedRuns, Passed: r.Passed, CreatedAt: r.CreatedAt}
}

type simListArgs struct {
	Limit int `json:"limit,omitempty" jsonschema:"at most this many, up to 200; default 50"`
}

func (s *server) simulationsList(ctx context.Context, c caller, in simListArgs) (any, error) {
	list, err := s.eng.Simulations(ctx, c.tenant, min(in.Limit, maxList))
	if err != nil {
		return nil, err
	}
	out := make([]simulationLine, len(list))
	for i, r := range list {
		out[i] = lineOf(r)
	}
	return map[string]any{"simulations": out}, nil
}

func (s *server) simulationGet(ctx context.Context, c caller, in idArgs) (any, error) {
	r, err := s.eng.Simulation(ctx, c.tenant, in.ID)
	if err != nil {
		return nil, err
	}
	runs := []map[string]any{}
	if r.Result != nil {
		for i := range r.Result.Runs {
			run := &r.Result.Runs[i]
			runs = append(runs, map[string]any{"run": run.Run, "status": run.Status, "passed": run.Passed(), "failure": clip(run.Failure, failureClip)})
		}
	}
	return map[string]any{"simulation": lineOf(r), "failure": clip(r.Failure, failureClip), "runs": runs}, nil
}

type coverageArgs struct {
	ID  string   `json:"id,omitempty" jsonschema:"one simulation id"`
	IDs []string `json:"ids,omitempty" jsonschema:"up to 50 simulation ids of the same workflow snapshot, merged into one coverage; instead of id"`
}

func (s *server) simulationCoverage(ctx context.Context, c caller, in coverageArgs) (any, error) {
	ids := in.IDs
	if in.ID != "" {
		if len(ids) > 0 {
			return nil, clientError("give id or ids, not both")
		}
		ids = []string{in.ID}
	}
	st, err := s.eng.SimulationsCoverage(ctx, c.tenant, ids)
	if err != nil {
		return nil, err
	}
	nodes := map[string]any{}
	for id, n := range st.Nodes {
		nodes[id] = map[string]any{"status": n.Status}
	}
	return map[string]any{"code_hash": st.CodeHash, "nodes": nodes, "edges": st.Edges}, nil
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	// Cut on a rune boundary: a clipped multi-byte character is invalid UTF-8
	// and some clients refuse the whole result for it.
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n] + "..."
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
