package api

import (
	"net/http"
	"strings"
)

// getFlowState serves the status of an instance's diagram in the shape of
// Flowit's status plugin. It is a read of the instance, so it needs what
// reading an agent needs and nothing more: an instance of another tenant, a
// missing one and one that is no workflow are all 404.
func (s *Server) getFlowState(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	st, err := s.eng.FlowState(r.Context(), tenantOf(r), id)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// getSimulationCoverage serves what a finished simulation covered of its
// workflow's diagram. It needs what reading the simulation needs.
func (s *Server) getSimulationCoverage(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	st, err := s.eng.SimulationCoverage(r.Context(), tenantOf(r), id)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

// getSimulationsCoverage merges the coverage of the simulations named in ids.
func (s *Server) getSimulationsCoverage(w http.ResponseWriter, r *http.Request) {
	raw := r.URL.Query().Get("ids")
	if raw == "" {
		writeError(w, http.StatusBadRequest, "ids is required: a comma-separated list of simulation ids")
		return
	}
	st, err := s.eng.SimulationsCoverage(r.Context(), tenantOf(r), strings.Split(raw, ","))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}
