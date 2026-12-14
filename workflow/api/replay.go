package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/mind-vm/thinking-core/workflow"
)

// replayGuard lets the tenant token and principals holding the replay or the
// shadow role through. Shadow holders already see the same data class (real
// inputs and what real systems answered), so the role adds no exposure; the
// replay role alone is for a regression principal that must not read
// production live or spend the shadow budget. The simulator role never
// passes. The engine checks the same rule, so a route added later without
// this wrapper still cannot hand out a replay.
func (s *Server) replayGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a := actorOf(r)
		if !a.Admin && !slices.Contains(a.Roles, workflow.ReplayRole) && !slices.Contains(a.Roles, workflow.ShadowRole) {
			writeError(w, http.StatusForbidden, "replays read production data; they need the tenant token or the "+
				workflow.ReplayRole+" (or "+workflow.ShadowRole+") role")
			return
		}
		next(w, r)
	}
}

// replayJSON is a simulation's JSON plus what only a replay has. The replayed
// instance, how far the new code followed its record and the diff against what
// it did are in the report, under runs[].
type replayJSON struct {
	simulationJSON
	Sources   int        `json:"sources"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

func replayOf(r workflow.ReplayRecord) replayJSON {
	return replayJSON{simulationJSON: simulationOf(r.SimulationRecord), Sources: r.Sources, ExpiresAt: r.ExpiresAt}
}

func (s *Server) createReplay(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Scenario     json.RawMessage `json:"scenario"`
		ScenarioYAML string          `json:"scenario_yaml"`
		Definition   json.RawMessage `json:"definition"`
		Instances    []string        `json:"instances"`
		Window       *struct {
			Since time.Time `json:"since"`
			Until time.Time `json:"until"`
			Limit int       `json:"limit"`
		} `json:"window"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	sc, ok := parseScenarioBody(w, req.Scenario, req.ScenarioYAML)
	if !ok {
		return
	}
	rreq := workflow.ReplayRequest{Scenario: sc, Instances: req.Instances}
	if len(req.Definition) > 0 && string(req.Definition) != "null" {
		d, err := workflow.ParseDraft(req.Definition)
		if err != nil {
			s.fail(w, err)
			return
		}
		rreq.Definition = &d
	}
	if req.Window != nil {
		rreq.Window = &workflow.ShadowWindow{Since: req.Window.Since, Until: req.Window.Until, Limit: req.Window.Limit}
	}
	rec, err := s.eng.StartReplay(r.Context(), tenantOf(r), actorOf(r), rreq)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, replayOf(rec))
}

func (s *Server) getReplay(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	var wait time.Duration
	if v := r.URL.Query().Get("wait"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			writeError(w, http.StatusBadRequest, "wait must be a duration such as 30s")
			return
		}
		wait = min(d, maxWait)
	}
	rec, err := s.awaitReplay(r.Context(), tenantOf(r), actorOf(r), id, wait)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, replayOf(rec))
}

func (s *Server) awaitReplay(ctx context.Context, tenant string, actor workflow.Actor, id string, wait time.Duration) (workflow.ReplayRecord, error) {
	deadline := time.Now().Add(wait)
	for {
		rec, err := s.eng.ReplayRun(ctx, tenant, actor, id)
		if err != nil {
			return rec, err
		}
		if rec.Status == workflow.SimDone || rec.Status == workflow.SimFailed || !time.Now().Add(simPoll).Before(deadline) {
			return rec, nil
		}
		select {
		case <-ctx.Done():
			return rec, ctx.Err()
		case <-time.After(simPoll):
		}
	}
}

func (s *Server) listReplays(w http.ResponseWriter, r *http.Request) {
	limit := int64(0)
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "limit must be a non-negative integer")
			return
		}
		limit = n
	}
	list, err := s.eng.Replays(r.Context(), tenantOf(r), actorOf(r), int(limit))
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]replayJSON, len(list))
	for i, rec := range list {
		out[i] = replayOf(rec)
	}
	writeJSON(w, http.StatusOK, map[string]any{"replays": out})
}

func (s *Server) deleteReplay(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	if err := s.eng.DeleteReplay(r.Context(), tenantOf(r), actorOf(r), id); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// getReplayCase serves one run of a replay as a scenario file. It answers with
// text/yaml and not JSON because the file is meant to be saved and committed
// as it is, and it is never cached: it holds production data.
func (s *Server) getReplayCase(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	run, err := strconv.Atoi(r.PathValue("run"))
	if err != nil || run < 1 {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	b, err := s.eng.ReplayCase(r.Context(), tenantOf(r), actorOf(r), id, run)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/yaml; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}
