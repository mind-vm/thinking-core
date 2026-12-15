package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/diagram"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// The author and scenarios tiers are the `author` and `author.scenarios`
// packs for a person's token. Everything they do goes through
// workflow.AuthorTools, whose method set is pinned to what the assistant may
// do, so a tool here cannot grow into publishing or confirming by accident.

func authorTools() []tool {
	reg := func(name, desc string, readOnly bool, install func(s *server, srv *sdk.Server, t tool)) tool {
		return tool{name: name, tier: TierAuthor, description: desc, readOnly: readOnly, install: install}
	}
	return []tool{
		reg("catalog", "What a draft may name: agents, capabilities, effects and roles of this tenant.", true,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.catalog) }),
		reg("cases_list", "List the tenant's authoring cases, optionally by status.", true,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.casesList) }),
		reg("open_case", "Open an authoring case for a workflow: the intent, the criteria a person will confirm, and the interface the draft must keep. Nothing is built until a person confirms the criteria. Pass idempotency_key to make a retry the same case.", false,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.openCase) }),
		reg("revise_criteria", "Replace a case's criteria and, when given, its interface. A person must confirm again. Pass idempotency_key to make a retry the same write.", false,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.reviseCriteria) }),
		reg("add_criteria", "Append criteria to a case. Pass idempotency_key to make a retry the same write.", false,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.addCriteria) }),
		reg("case_info", "A case as the author sees it: criteria, interface, scenarios by name, the base code to change and what the engine's check said.", true,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.caseInfo) }),
		reg("check_workflow", "What a proposal would refuse about a draft, before any scenario runs. Needs a confirmed case.", true,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.checkWorkflow) }),
		reg("simulate", "Run the case's scenarios against a draft in this process. Needs the simulator role and a confirmed case.", true,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.simulate) }),
		reg("coverage", "Run the proposal check's mutation test over a draft: which behaviour no scenario notices. Needs the simulator role and a confirmed case.", true,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.coverage) }),
		reg("propose_workflow", "Store the draft as the next revision of the case's proposal and queue the engine's check. A person publishes; this does not. The one who wrote the case's scenarios cannot propose. Pass idempotency_key to make a retry the same proposal.", false,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.proposeWorkflow) }),
		reg("case_diagram", "The diagram of the draft a diagram case holds now (its latest edit's), as FlowJSON: meta.code_hash is the hash to name in the next diagram_edit or diagram_edit_propose, and data.edits on a node lists the edits it offers. Read it before proposing.", true,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.caseDiagram) }),
		reg("diagram_edit", "Change a workflow by editing its diagram: typed edits (set_threshold, add_approval, ...) applied to the code of a published version, named by its definition, base_version and code_hash (meta.code_hash of the diagram tool's answer). Pass case_id instead to edit the draft a case already holds; then code_hash is that draft's. The result is a draft in a case of its own, never a published version: another person confirms its criteria, the engine checks it, and a publisher publishes it. Refusals carry code, node and index. Pass idempotency_key to make a retry the same edit.", false,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.diagramEdit) }),
		reg("diagram_edit_propose", "Propose the draft a case's latest diagram edit produced, naming that edit's code_hash. The case must be confirmed, and the proposer must not have written its scenarios. This stores a proposal for the engine's check; a person publishes it. Pass idempotency_key to make a retry the same proposal.", false,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.diagramEditPropose) }),
		reg("case_withdraw_scenarios", "Take carried scenarios out of a diagram case that a person has not confirmed yet, because the edit made them false on purpose. Only carried scenarios, by name; the review lists what was withdrawn.", false,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.caseWithdrawScenarios) }),
		reg("proposal_get", "A proposal as its reviewer sees it: the check result, blockers, coverage, the diff against the base and what widened.", true,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.proposalGet) }),
		reg("start_simulation", "Queue a simulation of one scenario against the stored workflow version it names, and return it as queued; read it with simulation_get. Needs the simulator role. A scenario exported from production, a replay or a shadow run is refused.", false,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.startSimulation) }),
	}
}

func scenariosTools() []tool {
	reg := func(name, desc string, readOnly bool, install func(s *server, srv *sdk.Server, t tool)) tool {
		return tool{name: name, tier: TierScenarios, description: desc, readOnly: readOnly, install: install}
	}
	return []tool{
		reg("catalog", "What a scenario may name: agents, capabilities, effects and roles of this tenant.", true,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.catalog) }),
		reg("case_brief", "A case as the scenario writer sees it: criteria, interface and the scenarios so far. Never the code or its hash.", true,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.caseBrief) }),
		reg("check_scenario", "Check one scenario (an object, or its YAML text) against the rules a proposal's check applies, without storing it.", true,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.checkScenario) }),
		reg("submit_scenarios", "Append scenarios to a confirmed case. Pass idempotency_key to make a retry the same write.", false,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.submitScenarios) }),
	}
}

type caseArgs struct {
	CaseID string `json:"case_id" jsonschema:"the case id"`
}

type keyed struct {
	Key string `json:"idempotency_key,omitempty" jsonschema:"makes a retry the same write; reuse it only to retry"`
}

type draftArgs struct {
	CaseID string         `json:"case_id" jsonschema:"the case id"`
	Draft  map[string]any `json:"draft" jsonschema:"the workflow: {description, code, agents, packs, allow_irreversible?, limits?}; leave kind out"`
}

func (s *server) tools(c caller) (*workflow.AuthorTools, error) {
	return s.eng.AuthorTools(c.tenant, c.actor)
}

func (s *server) catalog(ctx context.Context, c caller, _ none) (any, error) {
	t, err := s.tools(c)
	if err != nil {
		return nil, err
	}
	return t.Catalog(ctx)
}

type casesListArgs struct {
	Status string `json:"status,omitempty" jsonschema:"only cases in this status"`
}

func (s *server) casesList(ctx context.Context, c caller, in casesListArgs) (any, error) {
	t, err := s.tools(c)
	if err != nil {
		return nil, err
	}
	list, err := t.Cases(ctx, in.Status)
	if err != nil {
		return nil, err
	}
	return map[string]any{"cases": nonNil(list[:min(len(list), maxList)])}, nil
}

type openCaseArgs struct {
	keyed
	Definition string         `json:"definition" jsonschema:"the workflow the case changes"`
	Intent     string         `json:"intent" jsonschema:"what should change and why"`
	Criteria   []string       `json:"criteria" jsonschema:"what a person must be able to rely on afterwards"`
	Interface  map[string]any `json:"interface,omitempty" jsonschema:"{input?, agents, signals, stages, roles, effects} the draft keeps"`
}

func (s *server) openCase(ctx context.Context, c caller, in openCaseArgs) (any, error) {
	t, err := s.tools(c)
	if err != nil {
		return nil, err
	}
	iface, err := interfaceOf(in.Interface)
	if err != nil {
		return nil, err
	}
	return t.OpenCase(ctx, workflow.OpenCaseSpec{DefinitionID: in.Definition, Intent: in.Intent, Criteria: in.Criteria, Interface: iface}, in.Key)
}

// interfaceOf is strict, as the pack's is: a misspelt field would otherwise
// quietly leave the interface the model thought it had set empty.
func interfaceOf(m map[string]any) (workflow.Interface, error) {
	var out workflow.Interface
	if m == nil {
		return out, nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return out, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return out, fmt.Errorf("%w: interface: %v; pass {input?, agents, signals, stages, roles, effects}", workflow.ErrInvalid, err)
	}
	return out, nil
}

type reviseArgs struct {
	keyed
	CaseID    string         `json:"case_id" jsonschema:"the case id"`
	Criteria  []string       `json:"criteria" jsonschema:"the complete new list"`
	Interface map[string]any `json:"interface,omitempty" jsonschema:"the new interface; omit to keep it"`
}

func (s *server) reviseCriteria(ctx context.Context, c caller, in reviseArgs) (any, error) {
	t, err := s.tools(c)
	if err != nil {
		return nil, err
	}
	var iface *workflow.Interface
	if in.Interface != nil {
		i, err := interfaceOf(in.Interface)
		if err != nil {
			return nil, err
		}
		iface = &i
	}
	return t.ReviseCriteria(ctx, in.CaseID, in.Criteria, iface, in.Key)
}

type addArgs struct {
	keyed
	CaseID   string   `json:"case_id" jsonschema:"the case id"`
	Criteria []string `json:"criteria" jsonschema:"criteria to append"`
}

func (s *server) addCriteria(ctx context.Context, c caller, in addArgs) (any, error) {
	t, err := s.tools(c)
	if err != nil {
		return nil, err
	}
	return t.AddCriteria(ctx, in.CaseID, in.Criteria, in.Key)
}

func (s *server) caseInfo(ctx context.Context, c caller, in caseArgs) (any, error) {
	t, err := s.tools(c)
	if err != nil {
		return nil, err
	}
	return t.CaseInfo(ctx, in.CaseID)
}

func (s *server) caseBrief(ctx context.Context, c caller, in caseArgs) (any, error) {
	t, err := s.tools(c)
	if err != nil {
		return nil, err
	}
	return t.Brief(ctx, in.CaseID)
}

func (s *server) checkWorkflow(ctx context.Context, c caller, in draftArgs) (any, error) {
	t, err := s.tools(c)
	if err != nil {
		return nil, err
	}
	return t.CheckWorkflow(ctx, in.CaseID, in.Draft)
}

type simulateArgs struct {
	draftArgs
	Scenarios []string `json:"scenarios,omitempty" jsonschema:"names of the case's scenarios to run; omit for all, at most 20"`
	Runs      int      `json:"runs,omitempty" jsonschema:"runs per scenario, 1 to 3; default 1"`
}

func (s *server) simulate(ctx context.Context, c caller, in simulateArgs) (any, error) {
	t, err := s.tools(c)
	if err != nil {
		return nil, err
	}
	return t.Simulate(ctx, in.CaseID, in.Draft, in.Scenarios, in.Runs)
}

func (s *server) coverage(ctx context.Context, c caller, in draftArgs) (any, error) {
	t, err := s.tools(c)
	if err != nil {
		return nil, err
	}
	return t.Coverage(ctx, in.CaseID, in.Draft)
}

type proposeArgs struct {
	keyed
	draftArgs
}

func (s *server) proposeWorkflow(ctx context.Context, c caller, in proposeArgs) (any, error) {
	t, err := s.tools(c)
	if err != nil {
		return nil, err
	}
	return t.Propose(ctx, in.CaseID, in.Draft, in.Key)
}

func (s *server) caseDiagram(ctx context.Context, c caller, in caseArgs) (any, error) {
	t, err := s.tools(c)
	if err != nil {
		return nil, err
	}
	out, err := t.CaseDiagram(ctx, in.CaseID)
	return out, clipped(err)
}

type diagramEditArgs struct {
	keyed
	Definition  string         `json:"definition,omitempty" jsonschema:"the workflow to edit; required unless case_id is given"`
	BaseVersion int            `json:"base_version,omitempty" jsonschema:"the version of the diagram you loaded; required unless case_id is given"`
	CaseID      string         `json:"case_id,omitempty" jsonschema:"a follow-up edit to the case an earlier edit opened"`
	CodeHash    string         `json:"code_hash" jsonschema:"meta.code_hash of the diagram you edited (for a follow-up, the code_hash of the case's latest edit)"`
	Edits       []diagram.Edit `json:"edits" jsonschema:"1 to 10 edits (maxItems 10), each addressed by a node id of the diagram; applied in order, all or nothing"`
}

func (s *server) diagramEdit(ctx context.Context, c caller, in diagramEditArgs) (any, error) {
	t, err := s.tools(c)
	if err != nil {
		return nil, err
	}
	if len(in.Edits) > maxEditsPerCall {
		return nil, clientError(fmt.Sprintf("%d edits, over the %d one call may make; send the rest as a follow-up with case_id", len(in.Edits), maxEditsPerCall))
	}
	out, err := t.EditDiagram(ctx, in.Definition, in.BaseVersion, in.CaseID, in.CodeHash, in.Edits, in.Key)
	var ee *diagram.EditError
	if errors.As(err, &ee) {
		// The refusal names the edit, the node and what to do; the model reads
		// the code to branch on and the index to know which of its edits.
		// Message already names the node; the node is not repeated, and what the
		// caller sent is clipped before it is echoed.
		return nil, clientError(fmt.Sprintf("edit refused: code=%s index=%d: %s", clip(ee.Code, 60), ee.Index, clip(ee.Message, 600)))
	}
	return out, clipped(err)
}

// maxEditsPerCall and maxWithdrawNames bound what a call may send; the schema
// text says so, and these are what refuse it.
const (
	maxEditsPerCall  = 10
	maxWithdrawNames = 100
)

// clipped keeps a refusal that echoes what the caller sent (a name, a hash, a
// node) from echoing it without bound. Other errors pass through for fail to
// classify.
func clipped(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, workflow.ErrInvalid), errors.Is(err, workflow.ErrState), errors.Is(err, workflow.ErrForbidden):
		return clientError(clip(err.Error(), 800))
	}
	return err
}

type diagramProposeArgs struct {
	keyed
	CaseID   string `json:"case_id" jsonschema:"the case id"`
	CodeHash string `json:"code_hash" jsonschema:"the code_hash of the case's latest edit, as you read it"`
}

func (s *server) diagramEditPropose(ctx context.Context, c caller, in diagramProposeArgs) (any, error) {
	t, err := s.tools(c)
	if err != nil {
		return nil, err
	}
	out, err := t.ProposeDiagramDraft(ctx, in.CaseID, in.CodeHash, in.Key)
	return out, clipped(err)
}

type withdrawArgs struct {
	CaseID    string   `json:"case_id" jsonschema:"the case id"`
	Scenarios []string `json:"scenarios" jsonschema:"names of carried scenarios to withdraw"`
}

func (s *server) caseWithdrawScenarios(ctx context.Context, c caller, in withdrawArgs) (any, error) {
	t, err := s.tools(c)
	if err != nil {
		return nil, err
	}
	if len(in.Scenarios) > maxWithdrawNames {
		return nil, clientError(fmt.Sprintf("%d scenario names, over the %d one call may withdraw", len(in.Scenarios), maxWithdrawNames))
	}
	out, err := t.WithdrawScenarios(ctx, in.CaseID, in.Scenarios)
	return out, clipped(err)
}

type proposalArgs struct {
	ID string `json:"id" jsonschema:"the proposal id"`
}

func (s *server) proposalGet(ctx context.Context, c caller, in proposalArgs) (any, error) {
	// Review has its own role check; the guard above it is this package's.
	return s.eng.Review(ctx, c.tenant, c.actor, in.ID)
}

type startSimArgs struct {
	Scenario any `json:"scenario" jsonschema:"one scenario: an object, or its YAML text; it names the stored workflow version it runs against"`
	Runs     int `json:"runs,omitempty" jsonschema:"runs, 1 up to the engine's limit; default 1"`
}

func (s *server) startSimulation(ctx context.Context, c caller, in startSimArgs) (any, error) {
	sc, err := scenarioFrom(in.Scenario)
	if err != nil {
		return nil, fmt.Errorf("%w: scenario: %v", workflow.ErrInvalid, err)
	}
	if sc.Probe != nil || sc.Model == scenario.ModelReal {
		// Refused before the engine so that no row is written; the engine would
		// refuse the assistant's actor too, but a probe is never an MCP client's
		// to start.
		return nil, fmt.Errorf("%w: scenario: a model probe spends the tenant's money; start it with the API or `workflow simulate --probe`", workflow.ErrInvalid)
	}
	rec, err := s.eng.StartSimulation(ctx, c.tenant, c.actor, workflow.SimulationRequest{Scenario: sc, Runs: in.Runs})
	if err != nil {
		return nil, err
	}
	return lineOf(rec), nil
}

type scenarioArgs struct {
	Scenario any `json:"scenario" jsonschema:"one scenario: an object, or its YAML text"`
}

func (s *server) checkScenario(_ context.Context, _ caller, in scenarioArgs) (any, error) {
	sc, err := scenarioFrom(in.Scenario)
	if err == nil {
		err = workflow.CheckScenario(sc, "")
	}
	if err != nil {
		return map[string]any{"ok": false, "problem": clip(err.Error(), 600)}, nil
	}
	return map[string]any{"ok": true, "name": sc.Name, "criteria": nonNil(sc.Criteria)}, nil
}

type submitArgs struct {
	keyed
	CaseID    string `json:"case_id" jsonschema:"the case id"`
	Scenarios []any  `json:"scenarios" jsonschema:"scenarios, each an object or the YAML text of one"`
}

func (s *server) submitScenarios(ctx context.Context, c caller, in submitArgs) (any, error) {
	t, err := s.tools(c)
	if err != nil {
		return nil, err
	}
	scs := make([]*scenario.Scenario, 0, len(in.Scenarios))
	for i, v := range in.Scenarios {
		sc, err := scenarioFrom(v)
		if err != nil {
			return nil, fmt.Errorf("%w: scenario %d: %v", workflow.ErrInvalid, i+1, err)
		}
		scs = append(scs, sc)
	}
	return t.SubmitScenarios(ctx, in.CaseID, scs, in.Key)
}

// scenarioFrom reads one scenario as the files do, so the message names the
// field a model must fix.
func scenarioFrom(v any) (*scenario.Scenario, error) {
	switch x := v.(type) {
	case string:
		return scenario.Parse([]byte(x))
	case map[string]any:
		b, err := json.Marshal(x)
		if err != nil {
			return nil, err
		}
		return scenario.Parse(b)
	}
	return nil, errors.New("a scenario is an object, or the YAML text of one")
}
