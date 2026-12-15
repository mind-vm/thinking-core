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
	if !validDiagramFormat(format) {
		writeError(w, http.StatusBadRequest, diagramFormatMsg)
		return
	}
	if format == "blueprint" {
		env, err := s.eng.Blueprint(r.Context(), tenantOf(r), r.PathValue("id"), version)
		if err != nil {
			s.fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, env)
		return
	}
	if format == "mermaid" {
		m, err := s.eng.DiagramMermaid(r.Context(), tenantOf(r), r.PathValue("id"), version)
		if err != nil {
			s.fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(m))
		return
	}
	env, err := s.eng.Diagram(r.Context(), tenantOf(r), r.PathValue("id"), version)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, env)
}

const diagramFormatMsg = `format must be "flowjson", "mermaid" or "blueprint"`

func validDiagramFormat(f string) bool {
	return f == "" || f == "flowjson" || f == "mermaid" || f == "blueprint"
}
