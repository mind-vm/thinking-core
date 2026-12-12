package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/mind-vm/thinking-core/workflow"
)

type ctxKey struct{}

// caller is who a request's token stands for.
type caller struct {
	tenant string
	actor  workflow.Actor
}

func callerOf(r *http.Request) caller {
	c, _ := r.Context().Value(ctxKey{}).(caller)
	return c
}

// tenantOf is the tenant the request's token stands for. Handlers take it
// from here and never from the URL or body: nothing a client sends can name
// another tenant.
func tenantOf(r *http.Request) string { return callerOf(r).tenant }

// actorOf is who the request acts as, for the records it leaves.
func actorOf(r *http.Request) workflow.Actor { return callerOf(r).actor }

// admin lets only the tenant's own token through. Starting, steering and
// killing agents and publishing definitions are what the tenant's operator
// does; a principal exists to decide and answer, so its token is 403 here.
func (s *Server) admin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !actorOf(r).Admin {
			writeError(w, http.StatusForbidden, "this needs the tenant token")
			return
		}
		next(w, r)
	}
}

// auth resolves the bearer token to a tenant and an actor before any /v1
// handler runs. /healthz stays open so a load balancer needs no secret.
//
// The lookup is by the token's SHA-256, which is what the tenants and
// principals tables store. That makes the comparison an index lookup on a
// hash of a 256-bit random token: how long it takes says nothing about how
// close a guess was.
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
		c, found, err := s.lookup(r, sum[:])
		if err != nil {
			s.log.Error("workflow/api: token lookup", "error", err)
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
		if !found {
			unauthorized(w, "unknown bearer token")
			return
		}
		// X-Actor is the tenant client's word for which of its own people
		// acted. A principal already is one, and letting it name another would
		// let it sign decisions as somebody else.
		if c.actor.Admin {
			name := "tenant"
			if a := r.Header.Get("X-Actor"); a != "" {
				name += ":" + a
			}
			c.actor.Name = name
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, c)))
	})
}

func (s *Server) lookup(r *http.Request, hash []byte) (caller, bool, error) {
	var tenant string
	err := s.pool.QueryRow(r.Context(), `SELECT id::text FROM tenants WHERE token_hash = $1`, hash).Scan(&tenant)
	if err == nil {
		return caller{tenant: tenant, actor: workflow.Actor{Admin: true}}, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return caller{}, false, err
	}
	var name string
	var roles []string
	err = s.pool.QueryRow(r.Context(),
		`SELECT tenant_id::text, name, roles FROM principals WHERE token_hash = $1 AND revoked_at IS NULL`, hash).Scan(&tenant, &name, &roles)
	if errors.Is(err, pgx.ErrNoRows) {
		return caller{}, false, nil
	}
	if err != nil {
		return caller{}, false, err
	}
	return caller{tenant: tenant, actor: workflow.Actor{Name: name, Roles: roles}}, true, nil
}

func unauthorized(w http.ResponseWriter, msg string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="workflow"`)
	writeError(w, http.StatusUnauthorized, msg)
}
