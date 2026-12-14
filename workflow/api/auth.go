package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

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
// Resolving the token is Engine.Authenticate; only X-Actor is the API's own.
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
		tenant, actor, err := s.eng.Authenticate(r.Context(), token)
		if errors.Is(err, workflow.ErrNotFound) {
			unauthorized(w, "unknown bearer token")
			return
		}
		if err != nil {
			s.log.Error("workflow/api: token lookup", "error", err)
			writeError(w, http.StatusInternalServerError, "internal error")
			return
		}
		c := caller{tenant: tenant, actor: actor}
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

func unauthorized(w http.ResponseWriter, msg string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="workflow"`)
	writeError(w, http.StatusUnauthorized, msg)
}
