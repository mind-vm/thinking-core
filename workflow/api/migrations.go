package api

import (
	"net/http"

	"github.com/mind-vm/thinking-core/workflow"
)

// migrateRequest asks for waiting instances of one version to be moved to
// another. DryRun is a pointer so that leaving it out is a request the server
// refuses to guess: a rewrite of what an instance will run is not something to
// do because a field was forgotten.
type migrateRequest struct {
	From      int      `json:"from"`
	To        int      `json:"to"`
	DryRun    *bool    `json:"dry_run"`
	Instances []string `json:"instances"`
}

// migrateInstances is POST /v1/definitions/{id}/migrations. The answer is one
// result per instance considered (migrated, migratable, divergent, skipped,
// each with its reason); a request that cannot be answered at all is an error
// status. Only the tenant's token may ask, dry or not: a plan reads every
// instance's log.
func (s *Server) migrateInstances(w http.ResponseWriter, r *http.Request) {
	var req migrateRequest
	if !decode(w, r, &req, false) {
		return
	}
	if req.DryRun == nil {
		writeError(w, http.StatusBadRequest, `say "dry_run": true to see what would move, or "dry_run": false to move it`)
		return
	}
	res, err := s.eng.MigrateInstances(r.Context(), tenantOf(r), workflow.MigrationSpec{
		Definition: r.PathValue("id"), From: req.From, To: req.To, Instances: req.Instances,
		DryRun: *req.DryRun, By: actorOf(r),
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	if res == nil {
		res = []workflow.MigrationResult{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"dry_run": *req.DryRun, "results": res})
}
