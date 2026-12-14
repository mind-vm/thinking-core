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

// shadowRole is the role a principal needs, besides the tenant token, to use
// the shadow routes. It is deliberately not the simulator role: a shadow
// report carries what real instances were told and what production systems
// answered, and the simulator role is the one an authoring assistant holds.
const shadowRole = workflow.ShadowRole

// shadowGuard lets the tenant token and principals holding the shadow role
// through. The engine checks the same rule, so a route added later without
// this wrapper still cannot hand out a report.
func (s *Server) shadowGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a := actorOf(r)
		if !a.Admin && !slices.Contains(a.Roles, shadowRole) {
			writeError(w, http.StatusForbidden, "shadow runs read production data; they need the tenant token or the "+shadowRole+" role")
			return
		}
		next(w, r)
	}
}

// shadowJSON is a simulation's JSON plus what only a shadow run has. The
// replayed instance of each run is in the report, under runs[].source.
type shadowJSON struct {
	simulationJSON
	Sources    int        `json:"sources"`
	CostMicros int64      `json:"cost_micros"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	Hosts      []string   `json:"hosts"`
}

func shadowOf(r workflow.ShadowRecord) shadowJSON {
	hosts := r.Hosts
	if hosts == nil {
		// null would read as "no list" and break a client's .length.
		hosts = []string{}
	}
	return shadowJSON{simulationJSON: simulationOf(r.SimulationRecord), Sources: r.Sources,
		CostMicros: r.CostMicros, ExpiresAt: r.ExpiresAt, Hosts: hosts}
}

func (s *Server) createShadowRun(w http.ResponseWriter, r *http.Request) {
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
	sreq := workflow.ShadowRequest{Scenario: sc, Instances: req.Instances}
	if len(req.Definition) > 0 && string(req.Definition) != "null" {
		d, err := workflow.ParseDraft(req.Definition)
		if err != nil {
			s.fail(w, err)
			return
		}
		sreq.Definition = &d
	}
	if req.Window != nil {
		sreq.Window = &workflow.ShadowWindow{Since: req.Window.Since, Until: req.Window.Until, Limit: req.Window.Limit}
	}
	rec, err := s.eng.StartShadowRun(r.Context(), tenantOf(r), actorOf(r), sreq)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, shadowOf(rec))
}

func (s *Server) getShadowRun(w http.ResponseWriter, r *http.Request) {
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
	rec, err := s.awaitShadow(r.Context(), tenantOf(r), actorOf(r), id, wait)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, shadowOf(rec))
}

func (s *Server) awaitShadow(ctx context.Context, tenant string, actor workflow.Actor, id string, wait time.Duration) (workflow.ShadowRecord, error) {
	deadline := time.Now().Add(wait)
	for {
		rec, err := s.eng.ShadowRun(ctx, tenant, actor, id)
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

func (s *Server) listShadowRuns(w http.ResponseWriter, r *http.Request) {
	limit := int64(0)
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "limit must be a non-negative integer")
			return
		}
		limit = n
	}
	list, err := s.eng.ShadowRuns(r.Context(), tenantOf(r), actorOf(r), int(limit))
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]shadowJSON, len(list))
	for i, rec := range list {
		out[i] = shadowOf(rec)
	}
	writeJSON(w, http.StatusOK, map[string]any{"shadow_runs": out})
}

func (s *Server) deleteShadowRun(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	if err := s.eng.DeleteShadowRun(r.Context(), tenantOf(r), actorOf(r), id); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
