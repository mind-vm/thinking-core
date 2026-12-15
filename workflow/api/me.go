package api

import (
	"net/http"
	"time"
)

// getMe says who the bearer is, so the browser editor can decide which
// buttons to show. It answers from what auth already resolved plus the tenant's
// name; the token and its hash are never part of it.
func (s *Server) getMe(w http.ResponseWriter, r *http.Request) {
	a := actorOf(r)
	name, err := s.eng.TenantName(r.Context(), tenantOf(r))
	if err != nil {
		s.fail(w, err)
		return
	}
	// A nil slice would reach the client as null, and a UI doing roles.includes
	// would throw. The tenant token holds no roles: they are ignored for it.
	roles := []string{}
	if !a.Admin {
		roles = append(roles, a.Roles...)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name": a.Name, "admin": a.Admin, "roles": roles,
		"tenant": map[string]any{"id": tenantOf(r), "name": name},
	})
}

// listWorkflows is the editor's start page. Whoever may read a workflow's
// diagram may list the workflows: both are any token of the tenant.
func (s *Server) listWorkflows(w http.ResponseWriter, r *http.Request) {
	ws, err := s.eng.Workflows(r.Context(), tenantOf(r))
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]map[string]any, 0, len(ws))
	for _, x := range ws {
		out = append(out, map[string]any{
			"id": x.ID, "description": x.Description, "version": x.Version,
			"code_hash": x.CodeHash, "published_at": x.PublishedAt.Format(time.RFC3339Nano),
			"open_case": x.OpenCase,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"workflows": out})
}
