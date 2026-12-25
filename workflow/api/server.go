// Package api is the HTTP face of the workflow engine: agents started over
// POST, watched over Server-Sent Events, decided over another POST.
//
// Every route under /v1 acts for exactly one tenant, the one the bearer token
// belongs to. An id of another tenant's agent is a 404, the same as an id
// that does not exist.
package api

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mind-vm/thinking-core/workflow"
)

const maxBody = 1 << 20

// Config is what a Server needs. Engine may be insert-only: nothing here
// runs a phase.
type Config struct {
	Engine *workflow.Engine
	// Pool is the engine's database. Tokens are resolved by the engine, so the
	// API itself no longer reads it; the field stays for callers that set it.
	Pool *pgxpool.Pool
	// Hub supplies live wake-ups to the streams; the caller runs it.
	Hub    *Hub
	Logger *slog.Logger
	// Heartbeat is the idle interval of a stream. Default 15s, under the 30 to
	// 60s at which common proxies drop a silent connection.
	Heartbeat time.Duration
	// InboundReadTimeout bounds how long /hooks/{tenant} waits for a signed
	// call's body. Default 10s; a test shortens it.
	InboundReadTimeout time.Duration
}

// Server is the HTTP handler.
type Server struct {
	eng       *workflow.Engine
	pool      *pgxpool.Pool
	hub       *Hub
	log       *slog.Logger
	heartbeat time.Duration
	hookRead  time.Duration
}

// New returns the handler for the API.
func New(cfg Config) http.Handler {
	s := &Server{eng: cfg.Engine, pool: cfg.Pool, hub: cfg.Hub, log: cfg.Logger, heartbeat: cfg.Heartbeat, hookRead: cfg.InboundReadTimeout}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.heartbeat <= 0 {
		s.heartbeat = 15 * time.Second
	}
	if s.hookRead <= 0 {
		s.hookRead = 10 * time.Second
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /v1/agents", s.admin(s.createAgent))
	mux.HandleFunc("GET /v1/agents", s.listAgents)
	mux.HandleFunc("GET /v1/agents/{id}", s.getAgent)
	mux.HandleFunc("POST /v1/agents/{id}/messages", s.admin(s.message))
	mux.HandleFunc("POST /v1/agents/{id}/pause", s.admin(s.pause))
	mux.HandleFunc("POST /v1/agents/{id}/resume", s.admin(s.resume))
	mux.HandleFunc("POST /v1/agents/{id}/kill", s.admin(s.kill))
	mux.HandleFunc("POST /v1/agents/{id}/input", s.input)
	mux.HandleFunc("GET /v1/agents/{id}/steps", s.steps)
	mux.HandleFunc("GET /v1/agents/{id}/stream", s.stream)
	mux.HandleFunc("GET /v1/approvals", s.listApprovals)
	mux.HandleFunc("POST /v1/approvals/{id}", s.decide)
	mux.HandleFunc("POST /v1/approvals/{id}/withdraw", s.withdraw)
	mux.HandleFunc("POST /v1/approvals/{id}/postpone", s.postpone)
	mux.HandleFunc("GET /v1/effects", s.listEffects)
	mux.HandleFunc("POST /v1/effects/{id}", s.resolveEffect)
	mux.HandleFunc("POST /v1/effects/{id}/cancel", s.cancelEffect)
	mux.HandleFunc("PUT /v1/definitions/{id}", s.admin(s.putDefinition))
	mux.HandleFunc("GET /v1/definitions/{id}", s.getDefinition)
	mux.HandleFunc("GET /v1/definitions/{id}/versions/{version}", s.getDefinition)
	mux.HandleFunc("GET /v1/definitions/{id}/triggers", s.getTriggers)
	mux.HandleFunc("POST /v1/definitions/{id}/versions/{version}/kill", s.admin(s.killVersion))
	mux.HandleFunc("POST /v1/definitions/{id}/versions/{version}/unwatch", s.admin(s.unwatch))
	mux.HandleFunc("POST /v1/definitions/{id}/migrations", s.admin(s.migrateInstances))
	mux.HandleFunc("GET /v1/me", s.getMe)
	// The literal path is more specific than the {id} patterns below it.
	mux.HandleFunc("GET /v1/workflows", s.listWorkflows)
	mux.HandleFunc("GET /v1/workflows/{id}/diagram", s.getDiagram)
	mux.HandleFunc("GET /v1/workflows/instances/{id}/flowit-state", s.getFlowState)
	mux.HandleFunc("GET /v1/workflows/instances/{id}/flowit", s.streamFlowit)
	mux.HandleFunc("POST /v1/workflows/instances/{id}/signals", s.signaler(s.signalInstance))
	mux.HandleFunc("POST /v1/workflows/{definition}/signals", s.signaler(s.signalByKey))
	mux.HandleFunc("GET /v1/workflows/instances/{id}/signals", s.listSignals)
	mux.HandleFunc("POST /v1/simulations", s.simulator(s.createSimulation))
	mux.HandleFunc("GET /v1/simulations", s.simulator(s.listSimulations))
	mux.HandleFunc("GET /v1/simulations/{id}", s.simulator(s.getSimulation))
	// The literal segment is more specific than {id}, so "coverage" is never
	// read as a simulation id.
	mux.HandleFunc("GET /v1/simulations/coverage", s.simulator(s.getSimulationsCoverage))
	mux.HandleFunc("GET /v1/simulations/{id}/coverage", s.simulator(s.getSimulationCoverage))
	mux.HandleFunc("POST /v1/shadow-runs", s.shadowGuard(s.createShadowRun))
	mux.HandleFunc("GET /v1/shadow-runs", s.shadowGuard(s.listShadowRuns))
	mux.HandleFunc("GET /v1/shadow-runs/{id}", s.shadowGuard(s.getShadowRun))
	mux.HandleFunc("DELETE /v1/shadow-runs/{id}", s.shadowGuard(s.deleteShadowRun))
	mux.HandleFunc("POST /v1/replays", s.replayGuard(s.createReplay))
	mux.HandleFunc("GET /v1/replays", s.replayGuard(s.listReplays))
	mux.HandleFunc("GET /v1/replays/{id}", s.replayGuard(s.getReplay))
	mux.HandleFunc("GET /v1/replays/{id}/runs/{run}/case", s.replayGuard(s.getReplayCase))
	mux.HandleFunc("DELETE /v1/replays/{id}", s.replayGuard(s.deleteReplay))
	s.authoringRoutes(mux)
	mux.HandleFunc("POST /v1/agents/{id}/erase", s.admin(s.erase))
	mux.HandleFunc("GET /v1/retention", s.admin(s.listRetention))
	mux.HandleFunc("PUT /v1/retention", s.admin(s.setRetention))
	mux.HandleFunc("GET /v1/connections", s.admin(s.listConnections))
	mux.HandleFunc("POST /v1/connections/ready", s.admin(s.connectionReady))
	mux.HandleFunc("POST /v1/webhooks", s.admin(s.createWebhook))
	mux.HandleFunc("GET /v1/webhooks", s.admin(s.listWebhooks))
	mux.HandleFunc("DELETE /v1/webhooks/{id}", s.admin(s.deleteWebhook))
	mux.HandleFunc("POST /v1/inbound/secrets", s.admin(s.rotateInboundSecret))
	mux.HandleFunc("GET /v1/inbound/secrets", s.admin(s.listInboundSecrets))
	return s.hooksOrAuth(s.auth(mux))
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// validID guards the engine calls that hand an id to a uuid column: Postgres
// would answer a malformed one with an error, and that must be a 404.
func validID(id string) bool { return uuidRe.MatchString(id) }

// fail maps the engine's errors onto status codes. Anything else is ours, and
// its text stays in the log: it can name a table or a query.
func (s *Server) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, workflow.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, workflow.ErrForbidden):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, workflow.ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, workflow.ErrQuota):
		writeError(w, http.StatusTooManyRequests, err.Error())
	case errors.Is(err, workflow.ErrErased):
		writeError(w, http.StatusGone, err.Error())
	case errors.Is(err, workflow.ErrState):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, workflow.ErrInvalidDefinition), errors.Is(err, workflow.ErrUnknownPack):
		writeError(w, http.StatusBadRequest, err.Error())
	default:
		s.log.Error("workflow/api: request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// decode reads a JSON body into v. An empty body is allowed when optional:
// pause and resume have nothing to say. Unknown fields are refused, so a typo
// in an option is a 400 and not a silently ignored setting.
func decode(w http.ResponseWriter, r *http.Request, v any, optional bool) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	if errors.Is(err, io.EOF) && optional {
		return true
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

// pathAgent is the agent id of the route, or false after answering 404.
func pathAgent(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if !validID(id) {
		writeError(w, http.StatusNotFound, "not found")
		return "", false
	}
	return id, true
}

func queryInt(r *http.Request, name string) (int64, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return 0, true
	}
	n, err := strconv.ParseInt(v, 10, 64)
	return n, err == nil && n >= 0
}
