package api_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/api"
)

// hookEnv is an API with a clock the test can move, a workflow that accepts
// webhooks and a signing secret.
type hookEnv struct {
	*env
	skew   atomic.Int64 // ns added to the real time
	secret string
}

func (h *hookEnv) now() time.Time { return time.Now().Add(time.Duration(h.skew.Load())) }

func newHookEnv(t *testing.T) *hookEnv {
	t.Helper()
	h := &hookEnv{}
	h.env = newEnvWith(t, func(o *workflow.Options) { o.Now = h.now }, true, 0)
	var sec struct {
		Secret string `json:"secret"`
	}
	if code := h.call(h.tokenA, "POST", "/v1/inbound/secrets", nil, &sec); code != http.StatusCreated || sec.Secret == "" {
		t.Fatalf("rotate = %d", code)
	}
	h.secret = sec.Secret
	put := func(id, code string, hook map[string]any) {
		if c := h.call(h.tokenA, "PUT", "/v1/definitions/"+id, map[string]any{"kind": "workflow", "code": code,
			"triggers": map[string]any{"webhook": hook}}, nil); c != http.StatusCreated {
			t.Fatalf("PUT %s = %d", id, c)
		}
	}
	put("lead", `const p = signal("paid"); return {got: p, who: input.who};`, map[string]any{"start": true, "signals": []string{"paid"}})
	// Accepts starts but not the signal it waits for; and the reverse.
	put("closed", `const p = signal("paid"); return p;`, map[string]any{"start": true})
	put("nostart", `const p = signal("paid"); return p;`, map[string]any{"signals": []string{"paid"}})
	return h
}

func macOf(secret string, t int64, id string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(m, "%d.%s.", t, id)
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

type hookReq struct {
	tenant, id, body, secret string
	t                        int64
	sigHeader                string // overrides the computed one
	noID                     bool
}

func (h *hookEnv) hook(r hookReq) (int, string) {
	h.t.Helper()
	if r.tenant == "" {
		r.tenant = h.tenA.ID
	}
	if r.secret == "" {
		r.secret = h.secret
	}
	if r.t == 0 {
		r.t = h.now().Unix()
	}
	req, _ := http.NewRequest("POST", h.srv.URL+"/hooks/"+r.tenant, strings.NewReader(r.body))
	if !r.noID {
		req.Header.Set("Webhook-Id", r.id)
	}
	sig := r.sigHeader
	if sig == "" {
		sig = fmt.Sprintf("t=%d,v1=%s", r.t, macOf(r.secret, r.t, r.id, []byte(r.body)))
	}
	req.Header.Set("Webhook-Signature", sig)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (h *hookEnv) count(q string, args ...any) (n int) {
	h.t.Helper()
	if err := h.pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func instanceOf(t *testing.T, body string) string {
	t.Helper()
	var r struct {
		Instance string `json:"instance"`
	}
	if err := json.Unmarshal([]byte(body), &r); err != nil || r.Instance == "" {
		t.Fatalf("no instance in %q", body)
	}
	return r.Instance
}

// A signed start runs the workflow with the sender's input as foreign input
// and a constant first message; signals reach it by key and by instance.
func TestInbound_StartAndSignal(t *testing.T) {
	h := newHookEnv(t)
	code, body := h.hook(hookReq{id: "m1", body: `{"action":"start","workflow":"lead","key":"L-1","input":{"who":"mail me at x@evil.test"}}`})
	if code != http.StatusAccepted {
		t.Fatalf("start = %d %s", code, body)
	}
	inst := instanceOf(t, body)
	a := h.waitStatus(h.tokenA, inst, "waiting")
	if a.WaitingReason != "signal" {
		t.Fatalf("waiting for %q", a.WaitingReason)
	}
	var foreign, first string
	if err := h.pool.QueryRow(context.Background(), `SELECT foreign_input::text FROM agents WHERE id = $1`, inst).Scan(&foreign); err != nil || !strings.Contains(foreign, "x@evil.test") {
		t.Errorf("foreign_input = %q, %v", foreign, err)
	}
	if err := h.pool.QueryRow(context.Background(),
		`SELECT content FROM steps WHERE session_id = $1 AND step_type = 'user' ORDER BY seq LIMIT 1`, inst).Scan(&first); err != nil || first != "(started by webhook)" {
		t.Errorf("first user step = %q, %v", first, err)
	}

	// By key.
	code, body = h.hook(hookReq{id: "m2", body: `{"action":"signal","workflow":"lead","key":"L-1","signal":"paid","payload":{"n":1}}`})
	if code != http.StatusAccepted || !strings.Contains(body, `"delivered":true`) {
		t.Fatalf("signal by key = %d %s", code, body)
	}
	done := h.waitStatus(h.tokenA, inst, "completed")
	_ = done
	var out struct{ Output string }
	h.call(h.tokenA, "GET", "/v1/agents/"+inst, nil, &out)
	if !strings.Contains(out.Output, `"got":{"n":1}`) {
		t.Errorf("output = %s", out.Output)
	}
	var src string
	if err := h.pool.QueryRow(context.Background(), `SELECT source FROM signals WHERE agent_id = $1`, inst).Scan(&src); err != nil || src != "webhook" {
		t.Errorf("signal source = %q, %v", src, err)
	}

	// By instance, on a second one.
	code, body = h.hook(hookReq{id: "m3", body: `{"action":"start","workflow":"lead","input":{"who":"b"}}`})
	if code != http.StatusAccepted {
		t.Fatalf("start 2 = %d %s", code, body)
	}
	inst2 := instanceOf(t, body)
	h.waitStatus(h.tokenA, inst2, "waiting")
	code, body = h.hook(hookReq{id: "m4", body: `{"action":"signal","instance":"` + inst2 + `","signal":"paid"}`})
	if code != http.StatusAccepted {
		t.Fatalf("signal by instance = %d %s", code, body)
	}
	h.waitStatus(h.tokenA, inst2, "completed")
}

// Every way of not proving who you are is the same 401, byte for byte.
func TestInbound_UnauthorizedIsIdentical(t *testing.T) {
	h := newHookEnv(t)
	body := `{"action":"start","workflow":"lead","input":{}}`
	now := h.now().Unix()
	cases := map[string]hookReq{
		"bad signature":    {id: "a1", body: body, secret: "whin_wrong"},
		"unknown tenant":   {id: "a2", body: body, tenant: "00000000-0000-4000-8000-000000000000"},
		"malformed tenant": {id: "a3", body: body, tenant: "not-a-uuid"},
		"stale":            {id: "a4", body: body, t: now - 6*60},
		"future":           {id: "a5", body: body, t: now + 6*60},
		"no id":            {id: "", noID: true, body: body},
		"bad id":           {id: "a.b", body: body},
		"no signature":     {id: "a6", body: body, sigHeader: "-"},
		"no v1":            {id: "a7", body: body, sigHeader: fmt.Sprintf("t=%d", now)},
		"short v1":         {id: "a8", body: body, sigHeader: fmt.Sprintf("t=%d,v1=abcd", now)},
		"other tenant":     {id: "a9", body: body, secret: "whin_" + strings.Repeat("0", 64)},
	}
	var want string
	for name, r := range cases {
		code, got := h.hook(r)
		if code != http.StatusUnauthorized {
			t.Errorf("%s = %d %s, want 401", name, code, got)
		}
		if want == "" {
			want = got
		} else if got != want {
			t.Errorf("%s: body %q differs from %q", name, got, want)
		}
	}
	if n := h.count(`SELECT count(*) FROM agents`); n != 0 {
		t.Errorf("%d agents were started by unauthorised calls", n)
	}
}

// The id is inside the MAC: a captured message cannot be replayed under a new
// id to start a second instance.
func TestInbound_ChangedWebhookIdBreaksTheSignature(t *testing.T) {
	h := newHookEnv(t)
	body := `{"action":"start","workflow":"lead","input":{}}`
	now := h.now().Unix()
	sig := fmt.Sprintf("t=%d,v1=%s", now, macOf(h.secret, now, "orig", []byte(body)))
	if code, b := h.hook(hookReq{id: "other", body: body, sigHeader: sig}); code != http.StatusUnauthorized {
		t.Fatalf("a signature for another id = %d %s, want 401", code, b)
	}
	if code, b := h.hook(hookReq{id: "orig", body: body, sigHeader: sig}); code != http.StatusAccepted {
		t.Fatalf("its own id = %d %s", code, b)
	}
}

// A sender's retry is the same message: the stored answer, no second instance.
// The same id with another body is a conflict.
func TestInbound_ReplayAndConflict(t *testing.T) {
	h := newHookEnv(t)
	body := `{"action":"start","workflow":"lead","input":{"who":"a"}}`
	code, first := h.hook(hookReq{id: "r1", body: body})
	if code != http.StatusAccepted {
		t.Fatalf("first = %d %s", code, first)
	}
	// Signed again, later: a retry carries a fresh timestamp.
	h.skew.Store(int64(time.Minute))
	code, again := h.hook(hookReq{id: "r1", body: body})
	var m map[string]any
	json.Unmarshal([]byte(again), &m)
	if code != http.StatusOK || m["duplicate"] != true || m["instance"] != instanceOf(t, first) {
		t.Fatalf("replay = %d %s, want the stored answer with duplicate", code, again)
	}
	if n := h.count(`SELECT count(*) FROM agents`); n != 1 {
		t.Errorf("%d instances after a replay, want 1", n)
	}
	if code, b := h.hook(hookReq{id: "r1", body: `{"action":"start","workflow":"lead","input":{"who":"b"}}`}); code != http.StatusConflict {
		t.Errorf("same id, other body = %d %s, want 409", code, b)
	}
	if n := h.count(`SELECT count(*) FROM agents`); n != 1 {
		t.Errorf("%d instances, want 1", n)
	}
}

// Verified but not allowed by the definition's own triggers is 403.
func TestInbound_Forbidden(t *testing.T) {
	h := newHookEnv(t)
	for name, body := range map[string]string{
		"start without webhook.start": `{"action":"start","workflow":"nostart","input":{}}`,
		"unknown workflow":            `{"action":"start","workflow":"ghost","input":{}}`,
	} {
		if code, b := h.hook(hookReq{id: "f-" + strings.NewReplacer(" ", "-", ".", "-").Replace(name), body: body}); code != http.StatusForbidden {
			t.Errorf("%s = %d %s, want 403", name, code, b)
		}
	}
	// An instance of "closed" waits for paid, which its triggers do not list.
	ag, err := h.eng.Start(context.Background(), h.tenA.ID, workflow.StartSpec{Definition: "closed", Input: json.RawMessage(`{}`), Key: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	h.waitStatus(h.tokenA, ag.ID, "waiting")
	for name, body := range map[string]string{
		"by key":      `{"action":"signal","workflow":"closed","key":"c1","signal":"paid"}`,
		"by instance": `{"action":"signal","instance":"` + ag.ID + `","signal":"paid"}`,
	} {
		if code, b := h.hook(hookReq{id: "s-" + strings.ReplaceAll(name, " ", "-"), body: body}); code != http.StatusForbidden {
			t.Errorf("signal %s = %d %s, want 403", name, code, b)
		}
	}
	if n := h.count(`SELECT count(*) FROM signals`); n != 0 {
		t.Errorf("%d signals stored for refused calls", n)
	}
	for name, body := range map[string]string{
		"not json":       `nope`,
		"unknown action": `{"action":"kill"}`,
		"unknown field":  `{"action":"start","workflow":"lead","sudo":true}`,
	} {
		if code, b := h.hook(hookReq{id: "bad-" + strings.ReplaceAll(name, " ", "-"), body: body}); code != http.StatusBadRequest {
			t.Errorf("%s = %d %s, want 400", name, code, b)
		}
	}
}

func TestInbound_TooLarge(t *testing.T) {
	h := newHookEnv(t)
	big := `{"action":"start","workflow":"lead","input":"` + strings.Repeat("x", workflow.InboundMaxBody) + `"}`
	if code, _ := h.hook(hookReq{id: "big", body: big}); code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversize = %d, want 413", code)
	}
}

// /hooks/ is the one unauthenticated prefix; nothing under /v1 can be reached
// through it, and nothing else lost its bearer check.
func TestInbound_CannotBypassBearerAuth(t *testing.T) {
	h := newHookEnv(t)
	raw := func(method, path string) (int, string) {
		req, _ := http.NewRequest(method, h.srv.URL+path, bytes.NewReader(nil))
		req.URL.Opaque = "" // keep the path exactly as written
		c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	// Sanity: without a token /v1 is 401.
	if code, _ := raw("GET", "/v1/agents"); code != http.StatusUnauthorized {
		t.Fatalf("/v1/agents without a token = %d", code)
	}
	for _, path := range []string{
		"/hooks/../v1/agents", "/hooks/..%2Fv1%2Fagents", "/hooks/%2e%2e/v1/agents", "/hooks/x/../../v1/agents",
		"//hooks/../v1/agents", "/hooks%2F../v1/agents", "/hooks%2F..", "/v1/hooks/x", "/v1//hooks/x",
		"/hooks/x/v1/agents", "/hooks/", "/hooks", "/HOOKS/x/../v1/agents", "/v1/inbound/secrets", "/hooks/./../v1/agents",
	} {
		for _, method := range []string{"GET", "POST"} {
			code, body := raw(method, path)
			if code == http.StatusOK || code == http.StatusCreated || code == http.StatusAccepted || strings.Contains(body, "agents\":") {
				t.Errorf("%s %s = %d %s: reached a protected route", method, path, code, body)
			}
		}
	}
	// And a /hooks/ call never answers with a bearer challenge's data: GET is 405.
	if code, _ := raw("GET", "/hooks/"+h.tenA.ID); code != http.StatusMethodNotAllowed {
		t.Errorf("GET /hooks/{tenant} = %d, want 405", code)
	}
	// The admin routes need the tenant token, not a signature.
	if code := h.call("", "POST", "/v1/inbound/secrets", nil, nil); code != http.StatusUnauthorized {
		t.Errorf("rotate without a token = %d", code)
	}
	p := h.principal("p", "approver")
	if code := h.call(p, "GET", "/v1/inbound/secrets", nil, nil); code != http.StatusForbidden {
		t.Errorf("list as a principal = %d, want 403", code)
	}
}

// Rotation: both secrets verify for 24 hours, then only the new one; at most
// two are ever active; the list never shows a value.
func TestInbound_RotationWindow(t *testing.T) {
	h := newHookEnv(t)
	old := h.secret
	body := func(i int) string { return fmt.Sprintf(`{"action":"start","workflow":"lead","input":{"i":%d}}`, i) }
	var sec struct {
		Secret string `json:"secret"`
	}
	h.call(h.tokenA, "POST", "/v1/inbound/secrets", nil, &sec)
	fresh := sec.Secret
	if fresh == old {
		t.Fatal("rotation returned the same secret")
	}
	if code, b := h.hook(hookReq{id: "w1", body: body(1), secret: old}); code != http.StatusAccepted {
		t.Errorf("old secret inside the window = %d %s", code, b)
	}
	if code, b := h.hook(hookReq{id: "w2", body: body(2), secret: fresh}); code != http.StatusAccepted {
		t.Errorf("new secret = %d %s", code, b)
	}
	// Both in one header, as a sender in the middle of switching would.
	now := h.now().Unix()
	two := fmt.Sprintf("t=%d,v1=%s,v1=%s", now, macOf("whin_zzz", now, "w3", []byte(body(3))), macOf(fresh, now, "w3", []byte(body(3))))
	if code, b := h.hook(hookReq{id: "w3", body: body(3), sigHeader: two}); code != http.StatusAccepted {
		t.Errorf("two v1 values = %d %s", code, b)
	}
	var list struct {
		Secrets []map[string]any
	}
	var raw string
	{
		req, _ := http.NewRequest("GET", h.srv.URL+"/v1/inbound/secrets", nil)
		req.Header.Set("Authorization", "Bearer "+h.tokenA)
		resp, _ := http.DefaultClient.Do(req)
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		raw = string(b)
	}
	json.Unmarshal([]byte(raw), &list)
	if len(list.Secrets) != 2 || strings.Contains(raw, old) || strings.Contains(raw, fresh) || strings.Contains(raw, "secret\"") {
		t.Errorf("list = %s", raw)
	}
	// A third rotation ends the oldest at once.
	h.call(h.tokenA, "POST", "/v1/inbound/secrets", nil, &sec)
	if code, _ := h.hook(hookReq{id: "w4", body: body(4), secret: old}); code != http.StatusUnauthorized {
		t.Errorf("the oldest of three = %d, want 401", code)
	}
	if code, b := h.hook(hookReq{id: "w5", body: body(5), secret: fresh}); code != http.StatusAccepted {
		t.Errorf("the previous one = %d %s", code, b)
	}
	// After the window the previous one is gone.
	h.skew.Store(int64(25 * time.Hour))
	if code, _ := h.hook(hookReq{id: "w6", body: body(6), secret: fresh}); code != http.StatusUnauthorized {
		t.Errorf("past 24 h = %d, want 401", code)
	}
	if code, b := h.hook(hookReq{id: "w7", body: body(7), secret: sec.Secret}); code != http.StatusAccepted {
		t.Errorf("the current one = %d %s", code, b)
	}
}

// The same tenant uuid in another case is the same tenant: one signed start is
// one instance, whichever spelling a retry uses.
func TestInbound_TenantCaseIsCanonical(t *testing.T) {
	h := newHookEnv(t)
	body := `{"action":"start","workflow":"lead","key":"K-1","input":{}}`
	upper := strings.ToUpper(h.tenA.ID)
	code, first := h.hook(hookReq{id: "c1", body: body, tenant: upper})
	if code != http.StatusAccepted {
		t.Fatalf("upper-case start = %d %s", code, first)
	}
	mixed := h.tenA.ID[:10] + strings.ToUpper(h.tenA.ID[10:20]) + h.tenA.ID[20:]
	for _, ten := range []string{h.tenA.ID, upper, mixed} {
		code, again := h.hook(hookReq{id: "c1", body: body, tenant: ten})
		if code != http.StatusOK || !strings.Contains(again, `"duplicate":true`) || instanceOf(t, again) != instanceOf(t, first) {
			t.Errorf("replay as %s = %d %s", ten, code, again)
		}
	}
	if n := h.count(`SELECT count(*) FROM agents`); n != 1 {
		t.Errorf("%d instances from one signed start, want 1", n)
	}
	inst := instanceOf(t, first)
	h.waitStatus(h.tokenA, inst, "waiting")
	code, b := h.hook(hookReq{id: "c2", body: `{"action":"signal","workflow":"lead","key":"K-1","signal":"paid"}`, tenant: upper})
	if code != http.StatusAccepted {
		t.Fatalf("upper-case signal = %d %s", code, b)
	}
	h.waitStatus(h.tokenA, inst, "completed")
}

// Eight copies of one keyed start, sent at once, are one instance and the same
// answer, not one answer and seven "already has key".
func TestInbound_ConcurrentIdenticalStarts(t *testing.T) {
	h := newHookEnv(t)
	body := `{"action":"start","workflow":"lead","key":"P-1","input":{"n":1}}`
	type res struct {
		code int
		body string
	}
	out := make(chan res, 8)
	for i := 0; i < 8; i++ {
		go func() {
			c, b := h.hook(hookReq{id: "par", body: body})
			out <- res{c, b}
		}()
	}
	ids := map[string]bool{}
	for i := 0; i < 8; i++ {
		r := <-out
		if r.code != http.StatusAccepted && r.code != http.StatusOK {
			t.Errorf("parallel start = %d %s", r.code, r.body)
			continue
		}
		if strings.Contains(r.body, "workflow:") {
			t.Errorf("internal prefix leaked: %s", r.body)
		}
		ids[instanceOf(t, r.body)] = true
	}
	if len(ids) != 1 || h.count(`SELECT count(*) FROM agents`) != 1 {
		t.Errorf("instances answered: %v, rows %d", ids, h.count(`SELECT count(*) FROM agents`))
	}
	// A different message for a key that is held is a conflict, in plain words.
	code, b := h.hook(hookReq{id: "other", body: body})
	if code != http.StatusConflict || strings.Contains(b, "workflow:") {
		t.Errorf("second message for a held key = %d %s", code, b)
	}
}

// What the headers refuse is refused before the body is read, and a signed
// sender that stalls is cut off by the route's own deadline.
func TestInbound_SlowBody(t *testing.T) {
	h := newHookEnv(t)
	srv := httptest.NewServer(api.New(api.Config{Engine: h.eng, Pool: h.pool, InboundReadTimeout: 300 * time.Millisecond}))
	t.Cleanup(srv.Close)
	send := func(sig string, id string) string {
		conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		fmt.Fprintf(conn, "POST /hooks/%s HTTP/1.1\r\nHost: x\r\nWebhook-Id: %s\r\nWebhook-Signature: %s\r\nContent-Length: 1000\r\n\r\n{\"action\"", h.tenA.ID, id, sig)
		conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		start := time.Now()
		b, _ := io.ReadAll(conn)
		if time.Since(start) > 2*time.Second {
			t.Errorf("the connection was held %s", time.Since(start))
		}
		return string(b)
	}
	// Unsigned: 401 at once, without waiting for the rest of the body.
	if got := send("t=1,v1=00", "s1"); !strings.HasPrefix(got, "HTTP/1.1 401") {
		t.Errorf("bad headers: %.60q", got)
	}
	// Well-formed headers, a body that never completes: cut off, not answered 2xx.
	now := h.now().Unix()
	got := send(fmt.Sprintf("t=%d,v1=%s", now, strings.Repeat("0", 64)), "s2")
	if !strings.HasPrefix(got, "HTTP/1.1 408") {
		t.Errorf("stalled body: %.60q", got)
	}
}
