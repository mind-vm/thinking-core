package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/mind-vm/thinking-core/workflow"
)

type effectJSON struct {
	ID             string          `json:"id"`
	AgentID        string          `json:"agent_id"`
	Seq            int64           `json:"seq"`
	Index          int             `json:"index"`
	Name           string          `json:"name"`
	Class          string          `json:"class"`
	Args           json.RawMessage `json:"args"`
	Key            string          `json:"key"`
	Status         string          `json:"status"`
	Unrepeatable   bool            `json:"unrepeatable"`
	Attempts       int             `json:"attempts"`
	LastError      string          `json:"last_error,omitempty"`
	Connection     string          `json:"connection,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
	StartedAt      *time.Time      `json:"started_at,omitempty"`
	DeliveredAt    *time.Time      `json:"delivered_at,omitempty"`
	Decision       string          `json:"decision,omitempty"`
	DecidedBy      string          `json:"decided_by,omitempty"`
	DecisionReason string          `json:"decision_reason,omitempty"`
	DecidedAt      *time.Time      `json:"decided_at,omitempty"`
}

func (s *Server) listEffects(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	switch q.Get("status") {
	case "", workflow.EffectPending, workflow.EffectDelivered, workflow.EffectFailed, workflow.EffectCancelled, workflow.EffectUnclear, workflow.EffectBlocked:
	default:
		writeError(w, http.StatusBadRequest, "status is pending, delivered, failed, cancelled, unclear or blocked")
		return
	}
	limit, ok := queryInt(r, "limit")
	if !ok {
		writeError(w, http.StatusBadRequest, "limit must be a non-negative integer")
		return
	}
	list, err := s.eng.EffectsPage(r.Context(), tenantOf(r), q.Get("status"), q.Get("after"), int(limit))
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]effectJSON, len(list))
	for i, e := range list {
		out[i] = effectJSON{ID: e.ID, AgentID: e.AgentID, Seq: e.ScriptSeq, Index: e.CallIndex, Name: e.Name, Class: e.Class, Args: e.Args,
			Key: e.Key, Status: e.Status, Unrepeatable: e.Unrepeatable, Attempts: e.Attempts, LastError: e.LastError, Connection: e.Connection, CreatedAt: e.CreatedAt,
			StartedAt: e.StartedAt, DeliveredAt: e.DeliveredAt, Decision: string(e.Decision), DecidedBy: e.DecidedBy,
			DecisionReason: e.DecisionReason, DecidedAt: e.DecidedAt}
	}
	writeJSON(w, http.StatusOK, map[string]any{"effects": out})
}

func (s *Server) resolveEffect(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID(id) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	var req struct {
		Outcome string `json:"outcome"`
		Reason  string `json:"reason"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	if err := s.eng.ResolveEffect(r.Context(), tenantOf(r), id, workflow.EffectDecision{
		Outcome: workflow.EffectOutcome(req.Outcome), Reason: req.Reason, Actor: actorOf(r)}); err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": id, "outcome": req.Outcome})
}

func (s *Server) cancelEffect(w http.ResponseWriter, r *http.Request) {
	s.takeBack(w, r, "cancelled", s.eng.CancelEffect)
}

func (s *Server) withdraw(w http.ResponseWriter, r *http.Request) {
	s.takeBack(w, r, "withdrawn", s.eng.WithdrawApproval)
}

func (s *Server) takeBack(w http.ResponseWriter, r *http.Request, status string, do func(ctx context.Context, tenantID, id, reason string, actor workflow.Actor) error) {
	id := r.PathValue("id")
	if !validID(id) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	if !decode(w, r, &req, true) {
		return
	}
	if err := do(r.Context(), tenantOf(r), id, req.Reason, actorOf(r)); err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": id, "status": status})
}

func (s *Server) postpone(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID(id) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	var req struct {
		Until  time.Time `json:"until"`
		Reason string    `json:"reason"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	if err := s.eng.PostponeApproval(r.Context(), tenantOf(r), id, req.Until, req.Reason, actorOf(r)); err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "expires_at": req.Until})
}
