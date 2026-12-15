package workflow

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/mind-vm/thinking-core/workflow/diagram"
)

// DraftDiagram is the diagram of a draft a diagram edit produced, with the
// edits it offers (data.edits) and meta.code_hash the hash of the draft's own
// code: the hash a follow-up edit or a proposal must name. Meta.Version is the
// version the draft is based on, since it has none of its own yet.
func (e *Engine) DraftDiagram(ctx context.Context, tenantID string, raw json.RawMessage, baseVersion int) (diagram.Envelope, error) {
	def, err := ParseDraft(raw)
	if err != nil {
		return diagram.Envelope{}, fmt.Errorf("workflow: stored draft is unreadable: %w", err)
	}
	def.CodeHash = CodeHash(def.Code)
	def.Version = baseVersion
	agents, err := simAgentDefsQ(ctx, e.pool, tenantID, def)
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
// edit's. Reading it needs what reading the case needs.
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
	return e.DraftDiagram(ctx, tenantID, last.Definition, c.BaseVersion)
}
