package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/mind-vm/thinking-core/workflow"
)

func (s *Server) erase(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	err := s.eng.EraseContent(r.Context(), tenantOf(r), id, actorOf(r))
	var open *workflow.OpenDeliveriesError
	if errors.As(err, &open) {
		list := make([]map[string]string, len(open.Effects))
		for i, d := range open.Effects {
			list[i] = map[string]string{"id": d.ID, "agent_id": d.AgentID, "name": d.Name, "status": d.Status}
		}
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "effects": list})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "erased": true})
}

type retentionJSON struct {
	Definition string    `json:"definition,omitempty"`
	Days       int       `json:"days"`
	SetBy      string    `json:"set_by,omitempty"`
	SetAt      time.Time `json:"set_at"`
}

func (s *Server) listRetention(w http.ResponseWriter, r *http.Request) {
	list, err := s.eng.Retentions(r.Context(), tenantOf(r))
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]retentionJSON, len(list))
	for i, x := range list {
		out[i] = retentionJSON(x)
	}
	writeJSON(w, http.StatusOK, map[string]any{"retention": out})
}

func (s *Server) setRetention(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Definition string `json:"definition"`
		// Both are asked for: a body that leaves one out must not erase, nor
		// remove a deadline somebody relies on.
		Days   *int  `json:"days"`
		DryRun *bool `json:"dry_run"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	if req.Days == nil || req.DryRun == nil {
		writeError(w, http.StatusBadRequest, "days (0 removes the setting) and dry_run are required")
		return
	}
	due, err := s.eng.SetRetention(r.Context(), tenantOf(r), req.Definition, *req.Days, *req.DryRun, actorOf(r))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"definition": req.Definition, "days": *req.Days, "dry_run": *req.DryRun, "due": due})
}
