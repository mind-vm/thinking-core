package workflow

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/mind-vm/thinking-core/workflow/diagram"
	"github.com/mind-vm/thinking-core/workflow/pgstore"
)

// draftDefinition is the definition a diagram edit stored, with the hash of
// its own code and the version it is based on (it has none of its own yet),
// and the agents it pins. Both projections of a draft start here, so they
// cannot read different drafts.
func draftDefinition(ctx context.Context, q pgstore.Querier, tenantID string, raw json.RawMessage, baseVersion int) (Definition, map[string]Definition, error) {
	def, err := ParseDraft(raw)
	if err != nil {
		return Definition{}, nil, fmt.Errorf("workflow: stored draft is unreadable: %w", err)
	}
	def.CodeHash = CodeHash(def.Code)
	def.Version = baseVersion
	agents, err := simAgentDefsQ(ctx, q, tenantID, def)
	if err != nil {
		return Definition{}, nil, err
	}
	return def, agents, nil
}

// draftDiagram is the diagram of a draft a diagram edit produced, with the
// edits it offers (data.edits) and meta.code_hash the hash of the draft's own
// code: the hash a follow-up edit or a proposal must name. Meta.Version is the
// version the draft is based on, since it has none of its own yet.
func (e *Engine) draftDiagram(ctx context.Context, q pgstore.Querier, tenantID string, raw json.RawMessage, baseVersion int) (diagram.Envelope, error) {
	def, agents, err := draftDefinition(ctx, q, tenantID, raw, baseVersion)
	if err != nil {
		return diagram.Envelope{}, err
	}
	g, err := DiagramOf(e.opts, def, agents)
	if err != nil {
		return diagram.Envelope{}, err
	}
	return g.Envelope(diagram.Meta{Workflow: def.ID, Version: baseVersion, CodeHash: def.CodeHash}), nil
}

// CaseDiagram is the diagram of the draft a diagram case holds now, its latest
// edit's. Reading it needs what reading the case needs; data.edits is left out
// where an edit would be refused.
func (e *Engine) CaseDiagram(ctx context.Context, tenantID string, actor Actor, caseID string) (diagram.Envelope, error) {
	c, err := e.Case(ctx, tenantID, actor, caseID)
	if err != nil {
		return diagram.Envelope{}, err
	}
	if c.Origin != OriginDiagram {
		return diagram.Envelope{}, fmt.Errorf("%w: case %s is not a diagram case; it holds no draft of its own", ErrState, c.ID)
	}
	last, err := scanDiagramEdit(e.pool.QueryRow(ctx, `SELECT `+diagramEditCols+` FROM diagram_edits WHERE case_id = $1 ORDER BY seq DESC LIMIT 1`, c.ID))
	if err != nil {
		return diagram.Envelope{}, err
	}
	env, err := e.draftDiagram(ctx, e.pool, tenantID, last.Definition, c.BaseVersion)
	if err != nil {
		return diagram.Envelope{}, err
	}
	// A diagram that offers edits the engine would refuse is a trap: a closed
	// case takes none, and a caller without the author role may not make them.
	if c.Status == CaseClosed || !(actor.Admin || hasRole(actor, AuthorRole)) {
		for _, n := range env.Diagram.Nodes {
			delete(n.Data, "edits")
		}
	}
	return env, nil
}

// CaseBlueprint is CaseDiagram as a Blueprint. Where the diagram leaves
// data.edits out, the fields, binds and actions go: they are the same offer,
// and a field that submits an edit the engine would refuse is the same trap.
func (e *Engine) CaseBlueprint(ctx context.Context, tenantID string, actor Actor, caseID string) (diagram.BlueprintEnvelope, error) {
	c, err := e.Case(ctx, tenantID, actor, caseID)
	if err != nil {
		return diagram.BlueprintEnvelope{}, err
	}
	if c.Origin != OriginDiagram {
		return diagram.BlueprintEnvelope{}, fmt.Errorf("%w: case %s is not a diagram case; it holds no draft of its own", ErrState, c.ID)
	}
	last, err := scanDiagramEdit(e.pool.QueryRow(ctx, `SELECT `+diagramEditCols+` FROM diagram_edits WHERE case_id = $1 ORDER BY seq DESC LIMIT 1`, c.ID))
	if err != nil {
		return diagram.BlueprintEnvelope{}, err
	}
	def, agents, err := draftDefinition(ctx, e.pool, tenantID, last.Definition, c.BaseVersion)
	if err != nil {
		return diagram.BlueprintEnvelope{}, err
	}
	bp, err := BlueprintOf(e.opts, def, agents)
	if err != nil {
		return diagram.BlueprintEnvelope{}, err
	}
	if c.Status == CaseClosed || !(actor.Admin || hasRole(actor, AuthorRole)) {
		bp.WithoutEdits()
	}
	return bp.Envelope(diagram.Meta{Workflow: def.ID, Version: c.BaseVersion, CodeHash: def.CodeHash}), nil
}
