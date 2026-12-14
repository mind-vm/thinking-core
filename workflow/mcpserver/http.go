package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mind-vm/thinking-core/workflow"
)

// HTTPConfig is what HTTPHandler needs besides the engine.
type HTTPConfig struct {
	// Logger receives the errors a client is not told about.
	Logger *slog.Logger
	// AllowedOrigins (scheme://host[:port]) admit requests that carry an Origin
	// header from them: same-origin pages and non-browser clients. A request
	// with any other Origin is refused; one with no Origin is not affected.
	// There is no CORS preflight handling, so cross-origin browser pages are
	// not supported. A malformed entry, "null" included, is an error.
	AllowedOrigins []string
	// SessionTimeout closes a session that saw no request for this long;
	// zero means 30 minutes, because a forgotten session holds a server.
	SessionTimeout time.Duration
}

// DefaultHTTPSessionTimeout is the idle time after which a session is closed.
const DefaultHTTPSessionTimeout = 30 * time.Minute

// maxHTTPBody caps a request body. The tools take small arguments; the one
// large input is a scenario or a proposal's code, well inside 1 MiB.
const maxHTTPBody = 1 << 20

// HTTPHandler serves the MCP tools over streamable HTTP, one principal per
// bearer token. The token is verified by the engine's own Authenticate (the
// code path of the API), the session is bound to a hash of it (the SDK
// answers 403 when another token presents the session id), and each tool call
// resolves the token again, so a revocation takes effect on the next call.
// Tiers are chosen per session with ?tools= on the initialize request.
func HTTPHandler(eng *workflow.Engine, cfg HTTPConfig) (http.Handler, error) {
	if eng == nil {
		return nil, errors.New("mcpserver: no engine")
	}
	return newHTTPHandler(eng, cfg)
}

func newHTTPHandler(eng engineAPI, cfg HTTPConfig) (http.Handler, error) {
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	timeout := cfg.SessionTimeout
	if timeout <= 0 {
		timeout = DefaultHTTPSessionTimeout
	}
	// Checked first: a mistyped origin must stop the process at startup, not
	// leave an endpoint that silently admits fewer (or other) callers than
	// the operator wrote down.
	cop, err := crossOrigin(cfg.AllowedOrigins)
	if err != nil {
		return nil, err
	}
	h := &httpServer{eng: eng, log: log, origins: cfg.AllowedOrigins, stub: sdk.NewServer(&sdk.Implementation{Name: "workflow", Version: "1"}, nil)}

	sh := sdk.NewStreamableHTTPHandler(h.getServer, &sdk.StreamableHTTPOptions{
		SessionTimeout:      timeout,
		MaxRequestBodyBytes: maxHTTPBody,
		// Left on by default; named here because it is the DNS-rebinding
		// guard the MCP specification asks of a server on a local address.
		DisableLocalhostProtection: false,
	})
	var inner http.Handler = sh
	inner = h.tiersAtInitialize(inner)
	inner = auth.RequireBearerToken(h.verify, &auth.RequireBearerTokenOptions{
		// The token's life is the principal's, checked on every call; the SDK
		// would otherwise refuse a token without an expiry.
		AllowMissingExpiration: true,
	})(inner)
	return h.originCheck(cop.Handler(inner)), nil
}

func crossOrigin(origins []string) (*http.CrossOriginProtection, error) {
	cop := http.NewCrossOriginProtection()
	for _, o := range origins {
		if err := cop.AddTrustedOrigin(o); err != nil {
			return nil, fmt.Errorf("mcpserver: allowed origin %q: %w", o, err)
		}
	}
	return cop, nil
}

// ValidateAllowedOrigins reports the first malformed entry, so a caller can
// refuse to start before it opens anything.
func ValidateAllowedOrigins(origins []string) error {
	_, err := crossOrigin(origins)
	return err
}

type httpServer struct {
	eng     engineAPI
	log     *slog.Logger
	origins []string
	// stub answers getServer for requests that create no session.
	stub *sdk.Server
}

// originCheck refuses any request that names an origin outside the allow-list.
// http.CrossOriginProtection alone lets a cross-origin GET through (it guards
// unsafe methods), and the MCP specification wants Origin validated on all of
// them: a page the user has open must not be able to reach a local server.
func (h *httpServer) originCheck(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o := r.Header.Get("Origin"); o != "" && !slices.Contains(h.origins, o) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// verify turns a bearer token into the SDK's TokenInfo. Everything that is
// not "this token is fine" must wrap auth.ErrInvalidToken: the SDK answers any
// other error with a 500 whose body is the error text, which for a database
// error can carry SQL.
func (h *httpServer) verify(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
	_, actor, err := h.eng.Authenticate(ctx, token)
	switch {
	case errors.Is(err, workflow.ErrNotFound):
		return nil, fmt.Errorf("%w: unknown or revoked token", auth.ErrInvalidToken)
	case err != nil:
		h.log.Error("mcp http: authenticate failed", "err", err)
		return nil, fmt.Errorf("%w: internal error", auth.ErrInvalidToken)
	case actor.Admin:
		return nil, fmt.Errorf("%w: the MCP endpoint acts as a principal, not as the tenant; create one with `workflow principal create`", auth.ErrInvalidToken)
	}
	sum := sha256.Sum256([]byte(token))
	// UserID is what makes the SDK bind a session to this token: a later
	// request with another token gets 403, so a leaked session id alone, or
	// with someone else's valid token, acts as nobody.
	return &auth.TokenInfo{UserID: hex.EncodeToString(sum[:])}, nil
}

// sessionPlan is what the initialize request resolved to; it travels in the
// request's context from tiersAtInitialize to getServer.
type sessionPlan struct {
	tiers  []string
	tenant string
	actor  workflow.Actor
	// once and srv make the SDK's calls to getServer for one initialize
	// (it makes more than one) see the same server.
	once sync.Once
	srv  *sdk.Server
}

type planKey struct{}

// tiersFor reads ?tools= and checks the principal may be served them.
func (h *httpServer) tiersFor(ctx context.Context, r *http.Request) (*sessionPlan, error) {
	var asked []string
	if v := r.URL.Query().Get("tools"); v != "" {
		asked = strings.Split(v, ",")
	}
	tiers, err := validateTiers(asked)
	if err != nil {
		return nil, err
	}
	tenant, actor, aerr := h.eng.Authenticate(ctx, bearerOf(r.Header))
	if aerr != nil {
		return nil, errors.New("mcpserver: the token cannot be resolved")
	}
	for _, t := range tiers {
		if !holdsAny(actor, tierRoles[t]) {
			return nil, fmt.Errorf("mcpserver: tier %q needs the principal %q to hold %s", t, actor.Name, roleList(tierRoles[t]))
		}
	}
	return &sessionPlan{tiers: tiers, tenant: tenant, actor: actor}, nil
}

// tiersAtInitialize answers a bad ?tools= with a reason. Without it the SDK
// would only see a nil server and say 400. Later requests carry a session id
// and cannot change tiers: the session's server is fixed.
func (h *httpServer) tiersAtInitialize(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.Header.Get("Mcp-Session-Id") == "" {
			plan, err := h.tiersFor(r.Context(), r)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), planKey{}, plan))
			next.ServeHTTP(w, r)
			// Only a request the SDK turned into a session carries its id; a
			// refused one (bad Accept, Host, body) has none and is not logged.
			if sid := w.Header().Get("Mcp-Session-Id"); sid != "" {
				h.log.Info("mcp http session", "session", sid, "principal", plan.actor.Name, "tenant", plan.tenant, "tiers", plan.tiers)
			}
			return
		}
		next.ServeHTTP(w, r)
	})
}

// getServer is called by the SDK for every request, and more than once for an
// initialize (it reads the protocol versions off the result, then creates the
// session). So it returns a shared stub for a request that creates no session,
// and builds the real server once per initialize.
func (h *httpServer) getServer(r *http.Request) *sdk.Server {
	plan, _ := r.Context().Value(planKey{}).(*sessionPlan)
	if plan == nil {
		return h.stub
	}
	plan.once.Do(func() {
		s := &server{eng: h.eng, tenant: plan.tenant, name: plan.actor.Name, log: h.log,
			tokenOf: func(req *sdk.CallToolRequest) string {
				if req.Extra == nil {
					return ""
				}
				return bearerOf(req.Extra.Header)
			},
			sessionOf: func(req *sdk.CallToolRequest) string {
				if req.Session == nil {
					return ""
				}
				return req.Session.ID()
			}}
		plan.srv = s.build(plan.tiers)
	})
	return plan.srv
}

func bearerOf(h http.Header) string {
	f := strings.Fields(h.Get("Authorization"))
	if len(f) == 2 && strings.EqualFold(f[0], "bearer") {
		return f[1]
	}
	return ""
}
