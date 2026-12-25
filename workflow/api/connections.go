package api

import (
	"net/http"
	"time"
)

type connectionJSON struct {
	Connection string    `json:"connection"`
	Since      time.Time `json:"since"`
	Agents     int       `json:"agents"`
	Effects    int       `json:"effects"`
}

func (s *Server) listConnections(w http.ResponseWriter, r *http.Request) {
	list, err := s.eng.ConnectionsNeeded(r.Context(), tenantOf(r))
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]connectionJSON, len(list))
	for i, c := range list {
		out[i] = connectionJSON(c)
	}
	writeJSON(w, http.StatusOK, map[string]any{"connections": out})
}

func (s *Server) connectionReady(w http.ResponseWriter, r *http.Request) {
	// In the body and not the path: the name is the application's own and may
	// hold a slash.
	var req struct {
		Connection string `json:"connection"`
	}
	if !decode(w, r, &req, false) {
		return
	}
	n, err := s.eng.ConnectionReady(r.Context(), tenantOf(r), req.Connection)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"connection": req.Connection, "woken": n})
}
