package workflow

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/mind-vm/thinking-core/workflow/diagram"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// AuthorTools is the assistant's facade for a person's token: what an MCP
// server (or any other front door) calls on behalf of one principal. It is
// authorFacade in principal mode, so the two cannot drift, and it adds only
// what a person's call needs that an agent's does not: an explicit
// idempotency key, a case id on every call, and refusals for callers that
// would blur who wrote what.
//
// Its method set is pinned by a test, as the facade's is. There is no
// publish, confirm, decline, close or shadow method, and none may be added:
// the assistant proposes, a person decides, over every door.
type AuthorTools struct {
	f *authorFacade
}

// AuthorTools returns the assistant's functions for one principal of the
// tenant. It refuses the tenant's own token (an admin writes under no name the
// record could hold to account), an agent's actor (an agent has its pack, with
// its own ownership rule), and an engine started without Authoring, whose
// proposals could name no pack and would only fail later.
func (e *Engine) AuthorTools(tenantID string, actor Actor) (*AuthorTools, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return nil, err
	}
	switch {
	case actor.Admin:
		return nil, invalidf("the authoring tools act as a principal: create one with `workflow principal create` and give it the author role")
	case !slices.Contains(actor.Roles, AuthorRole):
		return nil, invalidf("the authoring tools need the %s role", AuthorRole)
	case actor.Name == "" || strings.HasPrefix(actor.Name, agentActorPrefix):
		return nil, invalidf("the authoring tools act as a named principal, not as an agent")
	case e.opts.Authoring == nil:
		return nil, invalidf("this engine has no authoring packs configured: start with --authoring-packs (or WORKFLOW_AUTHORING_PACKS)")
	}
	return &AuthorTools{f: &authorFacade{api: e, e: e, tenant: tenantID, actor: actor, principal: true}}, nil
}

// key refuses the key prefixes the engine itself writes under: the agent's
// "agent:" and the case's own "authoring:". A client that could send one could
// collide with the engine's retry of an unrelated write.
func (t *AuthorTools) key(k string) error {
	for _, p := range []string{"agent:", authoringKeyPrefix} {
		if strings.HasPrefix(k, p) {
			return invalidf("an idempotency key starting %q is reserved for the engine's own writes", p)
		}
	}
	return nil
}

func needCase(id string) error {
	if id == "" {
		return invalidf("pass the case id")
	}
	return nil
}

// Catalog is what a draft may name: agents, capabilities, effects, roles.
func (t *AuthorTools) Catalog(ctx context.Context) (any, error) { return t.f.Catalog(ctx) }

// Cases lists the tenant's cases, every principal's, as the HTTP route does.
func (t *AuthorTools) Cases(ctx context.Context, status string) ([]Case, error) {
	return t.f.e.Cases(ctx, t.f.tenant, t.f.actor, status)
}

// OpenCase opens a case owned by no workflow instance.
func (t *AuthorTools) OpenCase(ctx context.Context, spec OpenCaseSpec, key string) (any, error) {
	if err := t.key(key); err != nil {
		return nil, err
	}
	spec.IdempotencyKey = key
	c, err := t.f.api.OpenCase(ctx, t.f.tenant, t.f.actor, spec)
	if err != nil {
		return nil, err
	}
	return writeView(c), nil
}

// ReviseCriteria replaces the case's criteria and, when given, its interface.
func (t *AuthorTools) ReviseCriteria(ctx context.Context, caseID string, criteria []string, iface *Interface, key string) (any, error) {
	if err := t.key(key); err != nil {
		return nil, err
	}
	c, err := t.caseOf(ctx, caseID)
	if err != nil {
		return nil, err
	}
	c, err = t.f.api.ReviseCriteria(ctx, t.f.tenant, t.f.actor, c.ID, criteria, iface, key)
	if err != nil {
		return nil, err
	}
	return writeView(c), nil
}

// AddCriteria appends criteria to the case.
func (t *AuthorTools) AddCriteria(ctx context.Context, caseID string, criteria []string, key string) (any, error) {
	if err := t.key(key); err != nil {
		return nil, err
	}
	c, err := t.caseOf(ctx, caseID)
	if err != nil {
		return nil, err
	}
	c, err = t.f.api.AddCriteria(ctx, t.f.tenant, t.f.actor, c.ID, criteria, key)
	if err != nil {
		return nil, err
	}
	return writeView(c), nil
}

// CaseInfo is the author's view of a case, base code included.
func (t *AuthorTools) CaseInfo(ctx context.Context, caseID string) (any, error) {
	if err := needCase(caseID); err != nil {
		return nil, err
	}
	return t.f.CaseInfo(ctx, caseID)
}

// Brief is the scenario writer's view of a case: no code, no code hash.
func (t *AuthorTools) Brief(ctx context.Context, caseID string) (any, error) {
	if err := needCase(caseID); err != nil {
		return nil, err
	}
	return t.f.Brief(ctx, caseID)
}

// CheckWorkflow is what a proposal would refuse about a draft before any
// scenario runs.
func (t *AuthorTools) CheckWorkflow(ctx context.Context, caseID string, draft map[string]any) (any, error) {
	d, err := t.draft("checkWorkflow", caseID, draft)
	if err != nil {
		return nil, err
	}
	return t.f.CheckWorkflow(ctx, caseID, d)
}

// Simulate runs the case's scenarios against a draft in this process. It runs
// the draft's code, so it needs the simulator role as the HTTP route does.
func (t *AuthorTools) Simulate(ctx context.Context, caseID string, draft map[string]any, names []string, runs int) (any, error) {
	if err := requireRole(t.f.actor, "simulate", simulatorRole); err != nil {
		return nil, err
	}
	d, err := t.draft("simulate", caseID, draft)
	if err != nil {
		return nil, err
	}
	if len(names) > maxSimulateScenarios {
		return nil, invalidf("simulate: %d scenarios, over the %d one call runs; name a subset", len(names), maxSimulateScenarios)
	}
	if runs == 0 {
		runs = 1
	}
	if runs < 1 || runs > maxSimulateRuns {
		return nil, invalidf("simulate: runs is a number from 1 to %d", maxSimulateRuns)
	}
	return t.f.Simulate(ctx, caseID, d, names, runs)
}

// Coverage runs the proposal check's mutation test over a draft.
func (t *AuthorTools) Coverage(ctx context.Context, caseID string, draft map[string]any) (any, error) {
	if err := requireRole(t.f.actor, "coverage", simulatorRole); err != nil {
		return nil, err
	}
	d, err := t.draft("coverage", caseID, draft)
	if err != nil {
		return nil, err
	}
	return t.f.Coverage(ctx, caseID, d)
}

// Propose stores the draft as the next revision and queues the engine's check.
func (t *AuthorTools) Propose(ctx context.Context, caseID string, draft map[string]any, key string) (any, error) {
	if err := t.key(key); err != nil {
		return nil, err
	}
	d, err := t.draft("proposeWorkflow", caseID, draft)
	if err != nil {
		return nil, err
	}
	return t.f.Propose(ctx, caseID, d, key)
}

// SubmitScenarios appends scenarios to the case.
func (t *AuthorTools) SubmitScenarios(ctx context.Context, caseID string, scs []*scenario.Scenario, key string) (any, error) {
	if err := t.key(key); err != nil {
		return nil, err
	}
	if err := needCase(caseID); err != nil {
		return nil, err
	}
	if len(scs) == 0 {
		return nil, invalidf("submitScenarios: scenarios is a non-empty array")
	}
	return t.f.SubmitScenarios(ctx, caseID, scs, key)
}

// CaseDiagram is the diagram of the draft the case's latest edit produced,
// with data.edits and meta.code_hash: what an author reads before the next edit
// or before proposing it.
func (t *AuthorTools) CaseDiagram(ctx context.Context, caseID string) (any, error) {
	if err := needCase(caseID); err != nil {
		return nil, err
	}
	env, err := t.f.api.CaseDiagram(ctx, t.f.tenant, t.f.actor, caseID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"format": "flowjson", "diagram": env}, nil
}

// EditDiagram applies typed edits to a published version (a new case) or to
// the draft a case already holds (caseID set). The door is always MCP and the
// actor is the principal, so the review reads the edit as that person's, made
// through a client. The answer is a draft in a case of its own: another person
// confirms its criteria and a publisher publishes it, none of which is here.
func (t *AuthorTools) EditDiagram(ctx context.Context, definition string, baseVersion int, caseID, codeHash string, edits []diagram.Edit, key string) (any, error) {
	if err := t.key(key); err != nil {
		return nil, err
	}
	res, err := t.f.api.EditDiagram(ctx, t.f.tenant, t.f.actor, DiagramEditSpec{
		DefinitionID: definition, BaseVersion: baseVersion, CodeHash: codeHash, CaseID: caseID,
		Edits: edits, Via: ViaMCP, IdempotencyKey: key,
	})
	if err != nil {
		return nil, err
	}
	return editView(res), nil
}

// ProposeDiagramDraft proposes the draft the case's latest edit produced; the
// check, not this call, says whether it can be published.
func (t *AuthorTools) ProposeDiagramDraft(ctx context.Context, caseID, codeHash, key string) (any, error) {
	if err := t.key(key); err != nil {
		return nil, err
	}
	if err := needCase(caseID); err != nil {
		return nil, err
	}
	p, err := t.f.api.ProposeDiagramDraft(ctx, t.f.tenant, t.f.actor, caseID, codeHash, key)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"id": p.ID, "status": p.Status, "case_id": p.CaseID, "code_hash": p.CodeHash}
	if p.Failure != "" {
		out["failure"] = clipText(p.Failure, 600)
	}
	return out, nil
}

// WithdrawScenarios takes carried scenarios out of a diagram case that is
// still collecting its criteria.
func (t *AuthorTools) WithdrawScenarios(ctx context.Context, caseID string, names []string) (any, error) {
	if err := needCase(caseID); err != nil {
		return nil, err
	}
	c, err := t.f.api.WithdrawScenarios(ctx, t.f.tenant, t.f.actor, caseID, names)
	if err != nil {
		return nil, err
	}
	// The answer is what is left: the author names the next scenario to
	// withdraw from it, and sees which ones are carried and so withdrawable.
	out := caseView(c)
	delete(out, "intent")
	delete(out, "interface")
	return out, nil
}

// editView is an edit's answer without the whole draft: the author asked for a
// change and reads what changed, not the code again.
func editView(r DiagramEditResult) map[string]any {
	out := map[string]any{
		"case": writeView(r.Case),
		"edit": map[string]any{
			"id": r.Edit.ID, "case_id": r.Edit.CaseID, "seq": r.Edit.Seq, "by": r.Edit.By, "via": r.Edit.Via,
			"base_code_hash": r.Edit.BaseCodeHash, "code_hash": r.Edit.CodeHash,
			"steps": r.Edit.Steps, "renamed": r.Edit.Renamed, "warnings": r.Edit.Warnings,
		},
		"changes": r.Changes,
		"next":    r.Next,
	}
	if r.Proposal != nil {
		out["proposal"] = map[string]any{"id": r.Proposal.ID, "status": r.Proposal.Status}
	}
	return out
}

func (t *AuthorTools) caseOf(ctx context.Context, id string) (Case, error) {
	if err := needCase(id); err != nil {
		return Case{}, err
	}
	return t.f.caseOf(ctx, id)
}

func (t *AuthorTools) draft(name, caseID string, draft map[string]any) (json.RawMessage, error) {
	if err := needCase(caseID); err != nil {
		return nil, err
	}
	d, err := workflowDraft(name, draft)
	if err != nil {
		return nil, invalidf("%v", err)
	}
	return d, nil
}

// CheckScenario is what a scenario must be wherever it is judged, with no case
// in sight: the shape rules a proposal's check applies, without the database.
// workflowID is the definition the scenario must name; "" skips that check.
func CheckScenario(sc *scenario.Scenario, workflowID string) error {
	return checkScenarioShape(sc, workflowID)
}
