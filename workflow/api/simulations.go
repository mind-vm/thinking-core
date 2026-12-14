package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// simulatorRole is the role a principal needs to simulate. A simulation reads
// the tenant's definitions and policy and spends worker time, but changes
// nothing; that is a smaller power than the tenant token's, and an assistant
// that writes scenarios should hold only it.
const simulatorRole = "simulator"

// maxWait bounds ?wait=. A proxy in front of the API drops a silent request
// well before a minute is up, so a longer wait would only be cut.
const maxWait = 60 * time.Second

// simPoll is how often a waiting GET looks at the row. The row is the one
// source of truth, so the wait works across processes without a listener.
const simPoll = 250 * time.Millisecond

// simulator lets the tenant's own token and principals holding the simulator
// role through.
func (s *Server) simulator(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a := actorOf(r)
		if !a.Admin && !slices.Contains(a.Roles, simulatorRole) {
			writeError(w, http.StatusForbidden, "this needs the tenant token or the "+simulatorRole+" role")
			return
		}
		next(w, r)
	}
}

type simulationJSON struct {
	ID           string                 `json:"id"`
	Status       string                 `json:"status"`
	Scenario     string                 `json:"scenario"`
	CreatedBy    string                 `json:"created_by"`
	Runs         int                    `json:"runs"`
	FinishedRuns int                    `json:"finished_runs"`
	Passed       *int                   `json:"passed,omitempty"`
	Failure      string                 `json:"failure,omitempty"`
	Definition   scenario.DefinitionRef `json:"definition"`
	CreatedAt    time.Time              `json:"created_at"`
	StartedAt    *time.Time             `json:"started_at,omitempty"`
	FinishedAt   *time.Time             `json:"finished_at,omitempty"`
	Result       *scenario.Report       `json:"result,omitempty"`
	// Probe is present for a model probe: the passes it needs, and its verdict
	// (met, missed or incomplete) once it is done.
	Probe *probeJSON `json:"probe,omitempty"`
}

type probeJSON struct {
	Required int    `json:"required"`
	Verdict  string `json:"verdict,omitempty"`
}

func simulationOf(r workflow.SimulationRecord) simulationJSON {
	var probe *probeJSON
	if r.Probe != nil {
		probe = &probeJSON{Required: r.Probe.Required, Verdict: r.Probe.Verdict}
	}
	return simulationJSON{Probe: probe, ID: r.ID, Status: r.Status, Scenario: r.Scenario, CreatedBy: r.CreatedBy, Runs: r.Runs,
		FinishedRuns: r.FinishedRuns, Passed: r.Passed, Failure: r.Failure, Definition: r.Definition,
		CreatedAt: r.CreatedAt, StartedAt: r.StartedAt, FinishedAt: r.FinishedAt, Result: r.Result}
}

// createSimulation takes the scenario as a JSON object or as YAML text. Both
// go through scenario.Parse, so the file a CLI reads and the body an assistant
// posts are one format with one set of error messages.
func (s *Server) createSimulation(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Scenario     json.RawMessage `json:"scenario"`
		ScenarioYAML string          `json:"scenario_yaml"`
		Definition   json.RawMessage `json:"definition"`
		Runs         int             `json:"runs"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	sc, ok := parseScenarioBody(w, req.Scenario, req.ScenarioYAML)
	if !ok {
		return
	}
	sreq := workflow.SimulationRequest{Scenario: sc, Runs: req.Runs}
	if len(req.Definition) > 0 && string(req.Definition) != "null" {
		d, err := workflow.ParseDraft(req.Definition)
		if err != nil {
			s.fail(w, err)
			return
		}
		sreq.Definition = &d
	}
	rec, err := s.eng.StartSimulation(r.Context(), tenantOf(r), actorOf(r), sreq)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, simulationOf(rec))
}

// parseScenarioBody reads the scenario a request carries, as an object or as
// YAML text, and answers 400 itself when it cannot.
func parseScenarioBody(w http.ResponseWriter, obj json.RawMessage, yamlText string) (*scenario.Scenario, bool) {
	hasObj := len(obj) > 0 && string(obj) != "null"
	if hasObj == (yamlText != "") {
		writeError(w, http.StatusBadRequest, "give exactly one of scenario (an object) and scenario_yaml (text)")
		return nil, false
	}
	src := []byte(yamlText)
	if hasObj {
		src = obj
	}
	sc, err := scenario.Parse(src)
	if err != nil {
		writeError(w, http.StatusBadRequest, "scenario: "+err.Error())
		return nil, false
	}
	return sc, true
}

// getSimulation answers the simulation, waiting up to ?wait= for it to be
// done. The wait ends with the current state, not an error, when the time is
// up: the caller asks again.
func (s *Server) getSimulation(w http.ResponseWriter, r *http.Request) {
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
	rec, err := s.awaitSimulation(r.Context(), tenantOf(r), id, wait)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, simulationOf(rec))
}

func (s *Server) awaitSimulation(ctx context.Context, tenant, id string, wait time.Duration) (workflow.SimulationRecord, error) {
	deadline := time.Now().Add(wait)
	for {
		rec, err := s.eng.Simulation(ctx, tenant, id)
		if err != nil {
			return rec, err
		}
		if rec.Status == workflow.SimDone || rec.Status == workflow.SimFailed || !time.Now().Add(simPoll).Before(deadline) {
			return rec, nil
		}
		select {
		case <-ctx.Done():
			// The client went away; the answer has no reader.
			return rec, ctx.Err()
		case <-time.After(simPoll):
		}
	}
}

func (s *Server) listSimulations(w http.ResponseWriter, r *http.Request) {
	limit := int64(0)
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "limit must be a non-negative integer")
			return
		}
		limit = n
	}
	list, err := s.eng.Simulations(r.Context(), tenantOf(r), int(limit))
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]simulationJSON, len(list))
	for i, rec := range list {
		out[i] = simulationOf(rec)
	}
	writeJSON(w, http.StatusOK, map[string]any{"simulations": out})
}
