package api

import (
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/mind-vm/thinking-core/workflow"
)

// hooksOrAuth is the only place a request skips the bearer check, and it skips
// it for exactly one shape: /hooks/{one segment}. That call proves itself by
// signature inside the engine. It is decided here, before the mux, on the
// decoded path, and answered here: a path that merely starts with /hooks/
// (../v1/agents, a second segment) is a 404 and never reaches a /v1 handler,
// and anything that does not start with it goes through auth as before.
func (s *Server) hooksOrAuth(authed http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenant, ok := strings.CutPrefix(r.URL.Path, "/hooks/")
		if !ok {
			authed.ServeHTTP(w, r)
			return
		}
		if tenant == "" || strings.Contains(tenant, "/") {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeError(w, http.StatusMethodNotAllowed, "POST only")
			return
		}
		s.inbound(w, r, strings.ToLower(tenant))
	})
}

// inbound hands the call to the engine. It logs nothing of the request: the
// body is the sender's data and the headers carry the signature.
func (s *Server) inbound(w http.ResponseWriter, r *http.Request, tenant string) {
	// The server has no ReadTimeout (streams share it), so this route sets its
	// own deadline on the connection, first: even the answer below makes Go
	// drain an unread body, and a sender that stalls would hold that.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(s.hookRead))
	// Before the body is read: what the headers alone refuse costs nothing, and
	// a sender that cannot sign never gets to hold a connection open with a
	// body it drips. Closing after the answer is what stops the server from
	// reading that body to be polite.
	if !s.eng.InboundHeadersOK(tenant, r.Header) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(workflow.InboundUnauthorizedBody))
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, workflow.InboundMaxBody))
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		writeError(w, http.StatusRequestEntityTooLarge, "the body is too large")
		return
	}
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		writeError(w, http.StatusRequestTimeout, "the body was not received in time")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "the body could not be read")
		return
	}
	status, resp, err := s.eng.Inbound(r.Context(), tenant, r.Header, body)
	if err != nil {
		s.log.Error("workflow/api: inbound call failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(resp)
}

type inboundSecretJSON struct {
	ID        string     `json:"id"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at"`
	// Secret is set only in the response to rotating.
	Secret string `json:"secret,omitempty"`
}

func (s *Server) rotateInboundSecret(w http.ResponseWriter, r *http.Request) {
	sec, value, err := s.eng.RotateInboundSecret(r.Context(), tenantOf(r))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, inboundSecretJSON{ID: sec.ID, CreatedAt: sec.CreatedAt, ExpiresAt: sec.ExpiresAt, Secret: value})
}

func (s *Server) listInboundSecrets(w http.ResponseWriter, r *http.Request) {
	list, err := s.eng.InboundSecrets(r.Context(), tenantOf(r))
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]inboundSecretJSON, len(list))
	for i, x := range list {
		out[i] = inboundSecretJSON{ID: x.ID, CreatedAt: x.CreatedAt, ExpiresAt: x.ExpiresAt}
	}
	writeJSON(w, http.StatusOK, map[string]any{"secrets": out})
}
