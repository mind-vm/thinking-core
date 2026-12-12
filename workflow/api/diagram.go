package api

import (
	"net/http"
	"strconv"
)

// getDiagram serves the picture of a workflow version, derived from its stored
// code. Like reading a definition it needs no role: the code is what the
// caller can already read, and the diagram shows no more.
func (s *Server) getDiagram(w http.ResponseWriter, r *http.Request) {
	version := 0
	if v := r.URL.Query().Get("version"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "version must be a positive integer")
			return
		}
		version = n
	}
	format := r.URL.Query().Get("format")
	if format != "" && format != "flowjson" && format != "mermaid" {
		writeError(w, http.StatusBadRequest, `format must be "flowjson" or "mermaid"`)
		return
	}
	g, meta, err := s.eng.DiagramGraph(r.Context(), tenantOf(r), r.PathValue("id"), version)
	if err != nil {
		s.fail(w, err)
		return
	}
	if format == "mermaid" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(g.Mermaid()))
		return
	}
	writeJSON(w, http.StatusOK, g.Envelope(meta))
}
