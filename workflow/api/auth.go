package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
)

type ctxKey struct{}

// tenantOf is the tenant the request's token stands for. Handlers take it
// from here and never from the URL or body: nothing a client sends can name
// another tenant.
func tenantOf(r *http.Request) string {
	id, _ := r.Context().Value(ctxKey{}).(string)
	return id
}

// auth resolves the bearer token to a tenant before any /v1 handler runs.
// /healthz stays open so a load balancer needs no secret.
//
// The lookup is by the token's SHA-256, which is what the tenants table
// stores. That makes the comparison an index lookup on a hash of a 256-bit
// random token: how long it takes says nothing about how close a guess was.
func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || token == "" {
			unauthorized(w, "missing bearer token")
			return
		}
		sum := sha256.Sum256([]byte(token))
		var tenant string
		err := s.pool.QueryRow(r.Context(), `SELECT id::text FROM tenants WHERE token_hash = $1`, sum[:]).Scan(&tenant)
		if errors.Is(err, pgx.ErrNoRows) {
			unauthorized(w, "unknown bearer token")
			return
		}
		if err != nil {
			s.log.Error("workflow/api: token lookup", "error", err)
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, tenant)))
	})
}

func unauthorized(w http.ResponseWriter, msg string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="workflow"`)
	writeError(w, http.StatusUnauthorized, msg)
}
