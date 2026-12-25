package workflow

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/mind-vm/thinking-core/workflow/flowstate"
)

// flowEventTypes are the feed events the fold reads. The steps of the run
// matter only for their run_id, which says where the current run starts, so
// the query returns nothing else of them: a step's content can be large and
// the fold never looks at it.
var flowEventTypes = []string{
	"call", "approval", "approval_handed_over", "approval_decided",
	"effect_queued", "effect_delivered", "effect_failed", "effect_unclear", "effect_resolved", "effect_blocked",
	"agent_started", "agent_finished", "wait_timeout", "branch", "migrated",
}

// FlowState is the state of a workflow instance on its own diagram: the
// diagram of the version the instance holds (the one it was started with,
// unless a migration moved it), never simply the newest, and only the current
// run of it (a continueAsNew begins a new one). An instance
// that is not a workflow is ErrNotFound, like one of another tenant: there is
// no diagram to put a state on.
func (e *Engine) FlowState(ctx context.Context, tenantID, id string) (flowstate.State, error) {
	st, _, err := e.FlowRun(ctx, tenantID, id)
	return st, err
}

// FlowRun is FlowState together with the instance's status and failure text,
// read in one pass so a live stream decides "finished" from the same agent row
// the picture was folded for: a status read separately could be newer than the
// events and end the stream on a picture that is still missing its last nodes.
func (e *Engine) FlowRun(ctx context.Context, tenantID, id string) (flowstate.State, AgentView, error) {
	ag, err := e.Get(ctx, tenantID, id)
	if err != nil {
		return flowstate.State{}, AgentView{}, err
	}
	if ag.Kind != KindWorkflow {
		return flowstate.State{}, AgentView{}, ErrNotFound
	}
	d, err := loadDefinition(ctx, e.pool, tenantID, ag.DefinitionID, ag.DefinitionVersion)
	if err != nil {
		return flowstate.State{}, AgentView{}, err
	}
	r, _, err := e.renderDiagram(ctx, tenantID, d)
	if err != nil {
		return flowstate.State{}, AgentView{}, err
	}
	events, err := e.flowEvents(ctx, tenantID, ag.ID, ag.RunID)
	if err != nil {
		return flowstate.State{}, AgentView{}, err
	}
	return flowstate.Fold(r.graph, flowstate.AgentView{
		CodeHash: d.CodeHash, Status: string(ag.Status), WakeAt: ag.WakeAt, Failure: ag.Failure,
	}, events), AgentView{Status: string(ag.Status), Failure: ag.Failure}, nil
}

// AgentView is the part of an instance a stream needs after the fold.
type AgentView struct {
	Status  string
	Failure string
}

// flowEvents reads the events of the instance's current run, oldest first.
//
// Events are stamped with their run when written (events.run_id), so the run
// is an index lookup. An instance whose current run has no stamped event (all
// of its feed was written before the column existed) falls back to the
// payload's run_id: the run starts at the first event that carries it. That
// can lose the effects and children a run's first phase wrote before its
// steps, which is the gap the column closes; it is accepted for instances that
// predate it.
func (e *Engine) flowEvents(ctx context.Context, tenantID, agentID, runID string) ([]flowstate.Event, error) {
	var stamped bool
	if runID != "" {
		if err := e.pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM events WHERE agent_id = $1 AND run_id = $2)`, agentID, runID).Scan(&stamped); err != nil {
			return nil, fmt.Errorf("workflow: find the current run: %w", err)
		}
	}
	var rows pgx.Rows
	var err error
	if stamped {
		rows, err = e.pool.Query(ctx, `
			SELECT seq, type, payload::text, created_at FROM events
			 WHERE tenant_id = $1 AND agent_id = $2 AND run_id = $3 AND type = ANY($4)
			 ORDER BY id`, tenantID, agentID, runID, flowEventTypes)
	} else {
		rows, err = e.legacyFlowRows(ctx, tenantID, agentID)
	}
	if err != nil {
		return nil, fmt.Errorf("workflow: read events for the state: %w", err)
	}
	defer rows.Close()
	var out []flowstate.Event
	for rows.Next() {
		var seq *int64
		var typ, raw string
		var ev flowstate.Event
		if err := rows.Scan(&seq, &typ, &raw, &ev.Time); err != nil {
			return nil, err
		}
		var p struct {
			RunID      string   `json:"run_id"`
			Seq        *int64   `json:"seq"`
			Index      *int     `json:"index"`
			Name       string   `json:"name"`
			Verdict    string   `json:"verdict"`
			Error      string   `json:"error"`
			Sites      [][2]int `json:"sites"`
			Line       int      `json:"line"`
			Col        int      `json:"col"`
			Role       string   `json:"role"`
			ApprovalID string   `json:"approval_id"`
			Status     string   `json:"status"`
			Stage      string   `json:"stage"`
			Cause      string   `json:"cause"`
			Mode       string   `json:"mode"`
			Signal     string   `json:"signal"`
			Label      string   `json:"label"`
			Value      bool     `json:"value"`
		}
		// Content of a step is not needed and may be large; a payload that
		// does not decode is left out rather than failing the picture.
		if err := json.Unmarshal([]byte(raw), &p); err != nil && typ == "call" {
			continue
		}
		if stamped {
			// Every row is the current run's; the fold's own cut is then a no-op.
			p.RunID = runID
		}
		ev.Type, ev.RunID, ev.Name, ev.Verdict, ev.Error = typ, p.RunID, p.Name, p.Verdict, p.Error
		ev.Sites, ev.Role, ev.ApprovalID, ev.Status, ev.Stage, ev.Cause = p.Sites, p.Role, p.ApprovalID, p.Status, p.Stage, p.Cause
		ev.Mode, ev.Signal = p.Mode, p.Signal
		ev.Label, ev.Value = p.Label, p.Value
		if len(ev.Sites) == 0 && p.Line > 0 {
			ev.Sites = [][2]int{{p.Line, p.Col}}
		}
		// agent_started names the script's call by the event's own seq and an
		// index in the payload; the other events carry both in the payload.
		s := p.Seq
		if s == nil {
			s = seq
		}
		if s != nil && p.Index != nil {
			ev.Seq, ev.Index, ev.Keyed = *s, *p.Index, true
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// legacyFlowRows is the read for an instance with no stamped events.
func (e *Engine) legacyFlowRows(ctx context.Context, tenantID, agentID string) (pgx.Rows, error) {
	var from *int64
	err := e.pool.QueryRow(ctx, `
		SELECT min(id) FROM events WHERE tenant_id = $1 AND agent_id = $2
		   AND payload->>'run_id' = (SELECT payload->>'run_id' FROM events
		        WHERE tenant_id = $1 AND agent_id = $2 AND payload->>'run_id' IS NOT NULL ORDER BY id DESC LIMIT 1)`,
		tenantID, agentID).Scan(&from)
	if err != nil {
		return nil, err
	}
	if from == nil {
		from = new(int64)
		*from = 1<<62 - 1
	}
	return e.pool.Query(ctx, `
		SELECT seq, type,
		       CASE WHEN type = ANY($4) THEN payload::text ELSE json_build_object('run_id', payload->>'run_id')::text END,
		       created_at FROM events
		 WHERE tenant_id = $1 AND agent_id = $2 AND id >= $3
		   AND (type = ANY($4) OR payload->>'run_id' IS NOT NULL)
		 ORDER BY id`, tenantID, agentID, *from, flowEventTypes)
}
