package mcpserver

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mind-vm/thinking-core/workflow"
)

// httpRig serves the handler on a real listener, as `serve --mcp` does.
type httpRig struct {
	*rig
	srv *httptest.Server
	eng *flakyEngine
}

// flakyEngine lets a test fail Authenticate in ways the database would.
type flakyEngine struct {
	engineAPI
	mu       sync.Mutex
	err      error // returned by every Authenticate while set
	passOnce int   // that many calls pass before revokeNext takes effect
	revoke   bool  // after passOnce calls, answer ErrNotFound once
}

func (f *flakyEngine) Authenticate(ctx context.Context, token string) (string, workflow.Actor, error) {
	f.mu.Lock()
	if f.err != nil {
		err := f.err
		f.mu.Unlock()
		return "", workflow.Actor{}, err
	}
	if f.revoke {
		if f.passOnce == 0 {
			f.revoke = false
			f.mu.Unlock()
			return "", workflow.Actor{}, workflow.ErrNotFound
		}
		f.passOnce--
	}
	f.mu.Unlock()
	return f.engineAPI.Authenticate(ctx, token)
}

func newHTTPRig(t *testing.T, origins ...string) *httpRig {
	t.Helper()
	r := newRig(t)
	fe := &flakyEngine{engineAPI: r.eng}
	h, err := newHTTPHandler(fe, HTTPConfig{Logger: slog.New(slog.NewJSONHandler(r.logs, nil)), AllowedOrigins: origins})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/v1/mcp", h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &httpRig{rig: r, srv: srv, eng: fe}
}

type bearerRT struct{ token string }

func (b bearerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func (h *httpRig) url(query string) string {
	u := h.srv.URL + "/v1/mcp"
	if query != "" {
		u += "?" + query
	}
	return u
}

func (h *httpRig) client(token, query string) (*sdk.ClientSession, error) {
	ctx, cancel := context.WithCancel(context.Background())
	h.t.Cleanup(cancel)
	tr := &sdk.StreamableClientTransport{Endpoint: h.url(query), HTTPClient: &http.Client{Transport: bearerRT{token}}, DisableStandaloneSSE: true}
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, tr, nil)
	if err != nil {
		return nil, err
	}
	h.t.Cleanup(func() { _ = cs.Close() })
	return cs, nil
}

func (h *httpRig) mustClient(token, query string) *sdk.ClientSession {
	h.t.Helper()
	cs, err := h.client(token, query)
	if err != nil {
		h.t.Fatal(err)
	}
	return cs
}

const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
const listBody = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`

// raw posts a body with the headers a client would send, plus extras.
func (h *httpRig) raw(query, token, session, body string, extra map[string]string) (int, string, http.Header) {
	h.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.url(query), strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b), res.Header
}

func names(ts []*sdk.Tool) []string {
	var out []string
	for _, t := range ts {
		out = append(out, t.Name)
	}
	slices.Sort(out)
	return out
}

// (a) Over HTTP a session gets what stdio gets for the same tiers.
func TestHTTPToolsPerTierEqualStdio(t *testing.T) {
	h := newHTTPRig(t)
	tk := h.principal("p", workflow.AuthorRole)
	ops := h.principal("ops", workflow.MCPContentsRole, workflow.MCPOpsRole)
	for _, tiers := range [][]string{nil, {TierRead}, {TierAuthor}, {TierScenarios}, {TierContents, TierOps}} {
		tk := tk
		if slices.Contains(tiers, TierOps) {
			tk = ops
		}
		query := ""
		if tiers != nil {
			query = "tools=" + strings.Join(tiers, ",")
		}
		got := names(listTools(t, h.mustClient(tk, query)))
		want := names(listTools(t, h.rig.connect(tk, tiers...)))
		if !slices.Equal(got, want) || len(got) == 0 {
			t.Errorf("tiers %v: http %v, stdio %v", tiers, got, want)
		}
	}
}

// (b) A session id is worthless with another principal's token.
func TestHTTPSessionIsBoundToTheToken(t *testing.T) {
	h := newHTTPRig(t)
	a := h.principal("a", workflow.AuthorRole)
	b := h.principal("b", workflow.AuthorRole)
	cs := h.mustClient(a, "")
	code, body, _ := h.raw("", b, cs.ID(), listBody, nil)
	if code != http.StatusForbidden || !strings.Contains(body, "session user mismatch") {
		t.Errorf("other principal on the session: %d %q", code, body)
	}
	if code, body, _ := h.raw("", a, cs.ID(), listBody, nil); code != http.StatusOK {
		t.Errorf("same principal on its session: %d %q", code, body)
	}
}

// (c) A revoked token stops working on the next request, and a call that got
// past the verifier is still refused when the token turns out to be revoked.
func TestHTTPRevocationIsImmediate(t *testing.T) {
	h := newHTTPRig(t)
	tk := h.principal("p", workflow.AuthorRole)
	cs := h.mustClient(tk, "")
	if _, isErr := call(t, cs, "definitions_list", map[string]any{}); isErr {
		t.Fatal("call before revocation failed")
	}
	// The verifier passes, the per-call resolve then finds the token gone.
	h.eng.mu.Lock()
	h.eng.revoke, h.eng.passOnce = true, 1
	h.eng.mu.Unlock()
	text, isErr := call(t, cs, "definitions_list", map[string]any{})
	if !isErr || !strings.Contains(text, "no longer valid") {
		t.Errorf("revoked between verify and resolve: %q error=%v", text, isErr)
	}
	if err := h.eng.engineAPI.(*workflow.Engine).RevokePrincipal(context.Background(), h.tenant.ID, "p"); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := h.raw("", tk, cs.ID(), listBody, nil); code != http.StatusUnauthorized {
		t.Errorf("request after revocation: %d", code)
	}
	if _, err := cs.ListTools(context.Background(), nil); err == nil {
		t.Error("tools/list after revocation succeeded")
	}
}

// (d) The tenant's own token would hold every right at once.
func TestHTTPRefusesTheAdminToken(t *testing.T) {
	h := newHTTPRig(t)
	code, body, _ := h.raw("", h.adminTk, "", initBody, nil)
	if code != http.StatusUnauthorized || !strings.Contains(body, "acts as a principal") {
		t.Errorf("admin token: %d %q", code, body)
	}
	if code, _, _ := h.raw("", "nope", "", initBody, nil); code != http.StatusUnauthorized {
		t.Errorf("unknown token: %d", code)
	}
	if code, _, _ := h.raw("", "", "", initBody, nil); code != http.StatusUnauthorized {
		t.Errorf("no token: %d", code)
	}
}

// (e) A database error is a 401 with a generic text and a log line, never SQL.
func TestHTTPVerifierErrorDoesNotLeak(t *testing.T) {
	h := newHTTPRig(t)
	tk := h.principal("p", workflow.AuthorRole)
	h.eng.mu.Lock()
	h.eng.err = errors.New(`ERROR: relation "tokens" does not exist (SQLSTATE 42P01) SELECT secret FROM tokens`)
	h.eng.mu.Unlock()
	code, body, _ := h.raw("", tk, "", initBody, nil)
	if strings.Contains(body, "SQL") || strings.Contains(body, "tokens") || strings.Contains(body, "SELECT") {
		t.Errorf("response leaks the database error: %d %q", code, body)
	}
	if code == http.StatusOK || !strings.Contains(body, "internal error") {
		t.Errorf("want a generic refusal, got %d %q", code, body)
	}
	if !strings.Contains(h.logs.String(), "SQLSTATE 42P01") {
		t.Errorf("the error was not logged: %s", h.logs.String())
	}
}

// (f) Origin: foreign refused, allowed passes, cross-site fetch refused.
func TestHTTPOrigin(t *testing.T) {
	h := newHTTPRig(t, "https://app.example")
	tk := h.principal("p", workflow.AuthorRole)
	if code, _, _ := h.raw("", tk, "", initBody, map[string]string{"Origin": "https://evil.example"}); code != http.StatusForbidden {
		t.Errorf("foreign origin: %d", code)
	}
	if code, _, _ := h.raw("", tk, "", initBody, map[string]string{"Origin": "https://app.example"}); code != http.StatusOK {
		t.Errorf("allowed origin: %d", code)
	}
	if code, _, _ := h.raw("", tk, "", initBody, nil); code != http.StatusOK {
		t.Errorf("no origin: %d", code)
	}
	if code, _, _ := h.raw("", tk, "", initBody, map[string]string{"Sec-Fetch-Site": "cross-site"}); code != http.StatusForbidden {
		t.Errorf("cross-site fetch: %d", code)
	}
	req, _ := http.NewRequest(http.MethodGet, h.url(""), nil)
	req.Header.Set("Authorization", "Bearer "+tk)
	req.Header.Set("Origin", "https://evil.example")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("foreign origin on GET: %d", res.StatusCode)
	}
}

// (g) DNS rebinding: a loopback listener with a foreign Host is refused.
func TestHTTPLoopbackHostCheck(t *testing.T) {
	h := newHTTPRig(t)
	tk := h.principal("p", workflow.AuthorRole)
	req, _ := http.NewRequest(http.MethodPost, h.url(""), strings.NewReader(initBody))
	req.Host = "evil.example"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+tk)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("foreign Host on loopback: %d", res.StatusCode)
	}
}

// (h) A start over HTTP is recorded with the SDK session id.
func TestHTTPStartRecordsTheSession(t *testing.T) {
	h := newHTTPRig(t)
	h.fixture()
	tk := h.principal("ops", workflow.MCPOpsRole)
	cs := h.mustClient(tk, "tools=ops")
	text, isErr := call(t, cs, "start_instance", map[string]any{"definition": "wf", "input": map[string]any{"x": 2}, "key": "k1"})
	if isErr {
		t.Fatal(text)
	}
	var v struct {
		ID string `json:"id"`
	}
	mustUnmarshal(t, text, &v)
	var origin, ref, by string
	var foreign bool
	if err := h.pool.QueryRow(context.Background(),
		`SELECT origin, origin_ref, started_by, foreign_input IS NOT NULL FROM agents WHERE id = $1`, v.ID).Scan(&origin, &ref, &by, &foreign); err != nil {
		t.Fatal(err)
	}
	if origin != "mcp" || ref != cs.ID() || cs.ID() == "" || by != "ops" || !foreign {
		t.Errorf("row = %s %q (session %q) %s foreign=%v", origin, ref, cs.ID(), by, foreign)
	}
}

// (i) Tiers are checked at initialize, with a reason.
func TestHTTPTiersAreRefusedAtInitialize(t *testing.T) {
	h := newHTTPRig(t)
	tk := h.principal("p", workflow.AuthorRole)
	for query, want := range map[string]string{
		"tools=scenarios,read": "cannot be combined",
		"tools=bogus":          "unknown tool tier",
		"tools=ops":            "mcp.ops",
	} {
		code, body, _ := h.raw(query, tk, "", initBody, nil)
		if code != http.StatusBadRequest || !strings.Contains(body, want) {
			t.Errorf("%s: %d %q", query, code, body)
		}
		if _, err := h.client(tk, query); err == nil {
			t.Errorf("%s: client connected", query)
		}
	}
}

// A request body past the cap is refused before it is parsed.
func TestHTTPBodyIsCapped(t *testing.T) {
	h := newHTTPRig(t)
	tk := h.principal("p", workflow.AuthorRole)
	big := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"pad":"` + strings.Repeat("x", maxHTTPBody+10) + `"}}`
	if code, _, _ := h.raw("", tk, "", big, nil); code == http.StatusOK {
		t.Errorf("oversized body accepted: %d", code)
	}
}

// One initialize is one log line, with the session id; a refused one is none.
func TestHTTPLogsOneLinePerRealSession(t *testing.T) {
	h := newHTTPRig(t)
	tk := h.principal("p", workflow.AuthorRole)
	cs := h.mustClient(tk, "")
	if n := strings.Count(h.logs.String(), `"mcp http session"`); n != 1 || !strings.Contains(h.logs.String(), cs.ID()) {
		t.Errorf("want one line naming %q, got %d:\n%s", cs.ID(), n, h.logs.String())
	}
	before := strings.Count(h.logs.String(), `"mcp http session"`)
	if code, _, _ := h.raw("", tk, "", initBody, map[string]string{"Accept": "text/plain"}); code == http.StatusOK {
		t.Errorf("bad Accept accepted: %d", code)
	}
	if n := strings.Count(h.logs.String(), `"mcp http session"`); n != before {
		t.Errorf("a refused initialize was logged:\n%s", h.logs.String())
	}
}

// A malformed allowed origin stops startup and names the entry.
func TestHTTPRefusesMalformedAllowedOrigins(t *testing.T) {
	for _, o := range []string{"null", "app.example", "https://app.example/path", "*"} {
		_, err := newHTTPHandler(nil, HTTPConfig{AllowedOrigins: []string{"https://ok.example", o}})
		if err == nil || !strings.Contains(err.Error(), o) {
			t.Errorf("%q: err = %v", o, err)
		}
	}
}
