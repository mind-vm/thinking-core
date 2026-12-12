package api_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentrun"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/api"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/internal/pgtest"
)

const wait = 20 * time.Second

// env is an API over a real engine on its own database. Two tenants, so the
// isolation tests have somebody to be isolated from.
type env struct {
	t      *testing.T
	eng    *workflow.Engine
	srv    *httptest.Server
	llm    *fakellm.Server
	pool   *pgxpool.Pool
	tokenA string
	tenA   workflow.Tenant
	tokenB string
	wrote  interface{ Load() int64 }
	sent   interface{ Load() int64 }
}

// newEnv builds the stack. workers false makes an insert-only engine: agents
// then stay where the API put them, which is what the state-change tests need.
func newEnv(t *testing.T, workers bool, heartbeat time.Duration, replies ...string) *env {
	t.Helper()
	return newEnvWith(t, nil, workers, heartbeat, replies...)
}

// newEnvWith lets a test lay its own capabilities and effects over the engine's options.
func newEnvWith(t *testing.T, tune func(*workflow.Options), workers bool, heartbeat time.Duration, replies ...string) *env {
	t.Helper()
	pool := pgtest.New(t)
	srv := fakellm.New(t, replies...)
	client, err := llm.NewOpenAI(llm.Config{APIKey: "k", BaseURL: srv.URL, ChatModel: "m", MaxRetries: -1})
	if err != nil {
		t.Fatal(err)
	}
	w, wrote := fakellm.CountingPack("countWrite", sandbox.Write)
	s, sent := fakellm.CountingPack("countSend", sandbox.Irreversible)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	opts := workflow.Options{Pool: pool, Logger: log,
		Capabilities: map[string]agentloop.Capability{"countWrite": w, "countSend": s}}
	if workers {
		opts.LLM, opts.Workers = client, 2
	}
	if tune != nil {
		tune(&opts)
	}
	eng, err := workflow.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	if workers {
		if err := eng.StartWorker(context.Background()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = eng.StopAndCancel(ctx)
		})
	}
	hub := api.NewHub(pool, log)
	hctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); hub.Run(hctx) }()
	t.Cleanup(func() { stop(); <-done })
	select {
	case <-hub.Ready():
	case <-time.After(wait):
		t.Fatal("hub never started listening")
	}
	h := httptest.NewServer(api.New(api.Config{Engine: eng, Pool: pool, Hub: hub, Logger: log, Heartbeat: heartbeat}))
	t.Cleanup(h.Close)

	ctx := context.Background()
	tenA, tokA, err := eng.CreateTenant(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	_, tokB, err := eng.CreateTenant(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, pool: pool, eng: eng, srv: h, llm: srv, tokenA: tokA, tenA: tenA, tokenB: tokB, wrote: wrote, sent: sent}
	return e
}

// call makes a JSON request as the given token and decodes the answer.
func (e *env) call(token, method, path string, body any, out any, hdr ...string) int {
	e.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			e.t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			e.t.Fatalf("%s %s: undecodable body %q: %v", method, path, raw, err)
		}
	}
	return resp.StatusCode
}

func (e *env) define(token, id string, packs ...string) {
	e.t.Helper()
	body := map[string]any{"model": "m", "packs": packs}
	var out map[string]any
	if code := e.call(token, "PUT", "/v1/definitions/"+id, body, &out); code != http.StatusCreated {
		e.t.Fatalf("PUT definition = %d %v", code, out)
	}
}

type agentView struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	WaitingReason string `json:"waiting_reason"`
	Definition    string `json:"definition"`
}

func (e *env) start(token, def, msg string) agentView {
	e.t.Helper()
	var a agentView
	if code := e.call(token, "POST", "/v1/agents", map[string]any{"definition": def, "message": msg}, &a); code != http.StatusCreated {
		e.t.Fatalf("POST /v1/agents = %d", code)
	}
	return a
}

func (e *env) waitStatus(token, id, status string) agentView {
	e.t.Helper()
	deadline := time.Now().Add(wait)
	for {
		var a agentView
		e.call(token, "GET", "/v1/agents/"+id, nil, &a)
		if a.Status == status {
			return a
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("agent %s is %q, waited %s for %q", id, a.Status, wait, status)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// frame is one SSE frame as a client sees it.
type frame struct {
	ID    int64
	Event string
	Data  agentrun.Event
}

// sseReader reads frames off a stream. Comments are reported on their own
// channel so the heartbeat test can see them.
type sseReader struct {
	frames   chan frame
	comments chan string
	resp     *http.Response
	cancel   context.CancelFunc
}

func (e *env) open(token, id, lastEventID string) *sseReader {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", e.srv.URL+"/v1/agents/"+id+"/stream", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		e.t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		cancel()
		e.t.Fatalf("stream = %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		e.t.Fatalf("content type %q", ct)
	}
	r := &sseReader{frames: make(chan frame, 256), comments: make(chan string, 16), resp: resp, cancel: cancel}
	go func() {
		defer close(r.frames)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		var f frame
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if f.Event != "" {
					r.frames <- f
				}
				f = frame{}
			case strings.HasPrefix(line, ":"):
				select {
				case r.comments <- line:
				default:
				}
			case strings.HasPrefix(line, "id: "):
				f.ID, _ = strconv.ParseInt(line[4:], 10, 64)
			case strings.HasPrefix(line, "event: "):
				f.Event = line[7:]
			case strings.HasPrefix(line, "data: "):
				_ = json.Unmarshal([]byte(line[6:]), &f.Data)
			}
		}
	}()
	e.t.Cleanup(cancel)
	return r
}

// until reads frames until one satisfies match, failing at the timeout.
func (r *sseReader) until(t *testing.T, what string, match func(frame) bool) (seen []frame) {
	t.Helper()
	timeout := time.After(wait)
	for {
		select {
		case f, ok := <-r.frames:
			if !ok {
				t.Fatalf("stream closed while waiting for %s; saw %v", what, seen)
			}
			seen = append(seen, f)
			if match(f) {
				return seen
			}
		case <-timeout:
			t.Fatalf("timed out waiting for %s; saw %v", what, seen)
		}
	}
}

func isEvent(name string) func(frame) bool { return func(f frame) bool { return f.Event == name } }

func isStatus(to string) func(frame) bool {
	return func(f frame) bool { return f.Event == "status" && f.Data.Args["to"] == to }
}

func TestAuth(t *testing.T) {
	e := newEnv(t, false, 0)
	e.define(e.tokenA, "d")
	ag := e.start(e.tokenA, "d", "hi")

	for _, tc := range []struct{ name, token string }{{"no token", ""}, {"unknown token", "nope"}} {
		req, _ := http.NewRequest("GET", e.srv.URL+"/v1/agents/"+ag.ID, nil)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 401 || !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("%s: %d, WWW-Authenticate %q; want 401 with a Bearer challenge", tc.name, resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
		}
	}
	// A token is not a Basic credential, and a header without the scheme is no token.
	if code := e.call("", "GET", "/v1/agents", nil, nil, "Authorization", e.tokenA); code != 401 {
		t.Errorf("raw token without scheme = %d, want 401", code)
	}
	if code := e.call("", "GET", "/healthz", nil, nil); code != 200 {
		t.Errorf("/healthz without token = %d, want 200", code)
	}
}

func TestTenantIsolation(t *testing.T) {
	e := newEnv(t, false, 0)
	e.define(e.tokenA, "d")
	ag := e.start(e.tokenA, "d", "hi")

	// Tenant B sees A's agent as a 404 on every route that names it.
	for _, r := range []struct{ method, path string }{
		{"GET", "/v1/agents/" + ag.ID},
		{"GET", "/v1/agents/" + ag.ID + "/steps"},
		{"GET", "/v1/agents/" + ag.ID + "/stream"},
		{"POST", "/v1/agents/" + ag.ID + "/messages"},
		{"POST", "/v1/agents/" + ag.ID + "/pause"},
		{"POST", "/v1/agents/" + ag.ID + "/resume"},
		{"POST", "/v1/agents/" + ag.ID + "/kill"},
		{"POST", "/v1/agents/" + ag.ID + "/input"},
	} {
		var body any
		switch {
		case strings.HasSuffix(r.path, "messages"):
			body = map[string]string{"message": "x"}
		case strings.HasSuffix(r.path, "input"):
			body = map[string]any{"value": 1}
		}
		if code := e.call(e.tokenB, r.method, r.path, body, nil); code != 404 {
			t.Errorf("%s %s as the other tenant = %d, want 404", r.method, r.path, code)
		}
	}
	// And A's agent is untouched by those attempts.
	if a := e.waitStatus(e.tokenA, ag.ID, "running"); a.ID != ag.ID {
		t.Fatal("unexpected agent")
	}
	var list struct{ Agents []agentView }
	e.call(e.tokenB, "GET", "/v1/agents", nil, &list)
	if len(list.Agents) != 0 {
		t.Errorf("tenant B lists %d agents of A", len(list.Agents))
	}
	// B has no definition "d": starting one is a 404 too.
	if code := e.call(e.tokenB, "POST", "/v1/agents", map[string]any{"definition": "d", "message": "x"}, nil); code != 404 {
		t.Errorf("starting A's definition as B = %d, want 404", code)
	}
}

func TestAgentRoutesAndErrorMapping(t *testing.T) {
	e := newEnv(t, false, 0)
	tok := e.tokenA

	// Validation is 400 before the engine is asked.
	for name, body := range map[string]any{
		"empty":            "",
		"not json":         "{",
		"no message":       map[string]any{"definition": "d"},
		"no definition":    map[string]any{"message": "m"},
		"unknown field":    map[string]any{"definition": "d", "message": "m", "bogus": 1},
		"bad initial":      `{"definition":"d","message":"m","initial_state":}`,
		"negative version": map[string]any{"definition": "d", "message": "m", "version": -1},
	} {
		if code := e.call(tok, "POST", "/v1/agents", body, nil); code != 400 {
			t.Errorf("POST /v1/agents (%s) = %d, want 400", name, code)
		}
	}
	if code := e.call(tok, "POST", "/v1/agents", map[string]any{"definition": "missing", "message": "m"}, nil); code != 404 {
		t.Errorf("unknown definition = %d, want 404", code)
	}
	if code := e.call(tok, "PUT", "/v1/definitions/d", map[string]any{"system_prompt": "x"}, nil); code != 400 {
		t.Errorf("definition without model = %d, want 400", code)
	}
	// What the engine refuses about a definition is the client's to fix: 400
	// with the reason, not a 500 that hides it.
	for name, body := range map[string]any{
		"bad pricing": map[string]any{"model": "m", "pricing": map[string]any{"input_micros_per_mtok": -3}},
	} {
		var out map[string]any
		if code := e.call(tok, "PUT", "/v1/definitions/bad", body, &out); code != 400 || out["error"] == "internal error" {
			t.Errorf("PUT definition (%s) = %d %q, want 400 with the reason", name, code, out["error"])
		}
	}

	var v1, v2 map[string]any
	e.call(tok, "PUT", "/v1/definitions/d", map[string]any{"model": "m", "system_prompt": "one"}, &v1)
	e.call(tok, "PUT", "/v1/definitions/d", map[string]any{"model": "m", "system_prompt": "two"}, &v2)
	if v1["version"] != float64(1) || v2["version"] != float64(2) {
		t.Fatalf("versions = %v, %v; want 1 then 2", v1["version"], v2["version"])
	}

	ag := e.start(tok, "d", "hello")
	if ag.Status != "running" || ag.Definition != "d" {
		t.Fatalf("started agent = %+v", ag)
	}
	var list struct{ Agents []agentView }
	if code := e.call(tok, "GET", "/v1/agents?status=running", nil, &list); code != 200 || len(list.Agents) != 1 || list.Agents[0].ID != ag.ID {
		t.Fatalf("list running = %d %+v", code, list)
	}
	list.Agents = nil
	e.call(tok, "GET", "/v1/agents?status=completed", nil, &list)
	if len(list.Agents) != 0 {
		t.Fatalf("list completed = %+v, want none", list)
	}

	// Malformed and unknown ids are the same 404.
	for _, id := range []string{"nope", "00000000-0000-0000-0000-000000000000"} {
		if code := e.call(tok, "GET", "/v1/agents/"+id, nil, nil); code != 404 {
			t.Errorf("GET agent %q = %d, want 404", id, code)
		}
	}

	if code := e.call(tok, "POST", "/v1/agents/"+ag.ID+"/messages", map[string]string{"message": ""}, nil); code != 400 {
		t.Errorf("empty message = %d, want 400", code)
	}
	var a agentView
	if code := e.call(tok, "POST", "/v1/agents/"+ag.ID+"/messages", map[string]string{"message": "more"}, &a); code != 200 {
		t.Errorf("message = %d, want 200", code)
	}

	// pause, resume, kill, and the 409 of a state that does not allow it.
	if code := e.call(tok, "POST", "/v1/agents/"+ag.ID+"/pause", nil, &a); code != 200 || a.Status != "paused" {
		t.Fatalf("pause = %d %+v", code, a)
	}
	if code := e.call(tok, "POST", "/v1/agents/"+ag.ID+"/pause", nil, nil); code != 409 {
		t.Errorf("pause of a paused agent = %d, want 409", code)
	}
	if code := e.call(tok, "POST", "/v1/agents/"+ag.ID+"/resume", map[string]string{"message": "go on"}, &a); code != 200 || a.Status != "running" {
		t.Fatalf("resume = %d %+v", code, a)
	}
	if code := e.call(tok, "POST", "/v1/agents/"+ag.ID+"/kill", map[string]bool{"hard": true}, &a); code != 200 || a.Status != "killed" {
		t.Fatalf("kill = %d %+v", code, a)
	}
	if code := e.call(tok, "POST", "/v1/agents/"+ag.ID+"/kill", nil, nil); code != 200 {
		t.Errorf("killing a killed agent = %d, want 200", code)
	}
	if code := e.call(tok, "POST", "/v1/agents/"+ag.ID+"/resume", nil, nil); code != 409 {
		t.Errorf("resume of a killed agent = %d, want 409", code)
	}

	// No input is awaited, so an answer is a conflict, not a 500.
	if code := e.call(tok, "POST", "/v1/agents/"+ag.ID+"/input", map[string]any{"value": 1}, nil); code != 409 {
		t.Errorf("input to an agent not asking = %d, want 409", code)
	}
	if code := e.call(tok, "POST", "/v1/agents/"+ag.ID+"/input", map[string]any{}, nil); code != 400 {
		t.Errorf("input without value = %d, want 400", code)
	}

	var steps struct{ Steps []map[string]any }
	if code := e.call(tok, "GET", "/v1/agents/"+ag.ID+"/steps?after=0&limit=5", nil, &steps); code != 200 || steps.Steps == nil {
		t.Errorf("steps = %d %+v", code, steps)
	}
	if code := e.call(tok, "GET", "/v1/agents/"+ag.ID+"/steps?after=x", nil, nil); code != 400 {
		t.Errorf("steps?after=x = %d, want 400", code)
	}
}

const writeThenSend = `countWrite("a");
countSend("x");
answer("sent")`

func TestApprovalFlow(t *testing.T) {
	e := newEnv(t, true, 0, fakellm.Script(writeThenSend))
	tok := e.tokenA
	e.define(tok, "d", "countWrite", "countSend")
	ag := e.start(tok, "d", "go")
	w := e.waitStatus(tok, ag.ID, "waiting")
	if w.WaitingReason != "approval" {
		t.Fatalf("waiting for %q", w.WaitingReason)
	}

	var list struct {
		Approvals []struct {
			ID        string
			AgentID   string `json:"agent_id"`
			Func      string
			Status    string
			DecidedBy string `json:"decided_by"`
		}
	}
	if code := e.call(tok, "GET", "/v1/approvals?status=pending", nil, &list); code != 200 || len(list.Approvals) != 1 {
		t.Fatalf("pending approvals = %d %+v", code, list)
	}
	ap := list.Approvals[0]
	if ap.AgentID != ag.ID || ap.Func != "countSend" {
		t.Fatalf("approval = %+v", ap)
	}
	// The other tenant can neither see nor decide it.
	var other struct{ Approvals []any }
	e.call(e.tokenB, "GET", "/v1/approvals", nil, &other)
	if len(other.Approvals) != 0 {
		t.Errorf("tenant B sees %d approvals", len(other.Approvals))
	}
	if code := e.call(e.tokenB, "POST", "/v1/approvals/"+ap.ID, map[string]bool{"approve": true}, nil); code != 404 {
		t.Errorf("deciding another tenant's approval = %d, want 404", code)
	}
	if code := e.call(tok, "POST", "/v1/approvals/"+ap.ID, map[string]any{}, nil); code != 400 {
		t.Errorf("decision without approve = %d, want 400", code)
	}
	if code := e.call(tok, "POST", "/v1/approvals/not-a-uuid", map[string]bool{"approve": true}, nil); code != 404 {
		t.Errorf("malformed approval id = %d, want 404", code)
	}

	if code := e.call(tok, "POST", "/v1/approvals/"+ap.ID, map[string]bool{"approve": true}, nil, "X-Actor", "alice"); code != 200 {
		t.Fatalf("approve = %d", code)
	}
	e.waitStatus(tok, ag.ID, "completed")
	if code := e.call(tok, "POST", "/v1/approvals/"+ap.ID, map[string]bool{"approve": true}, nil); code != 409 {
		t.Errorf("deciding twice = %d, want 409", code)
	}
	list.Approvals = nil
	e.call(tok, "GET", "/v1/approvals?status=approved", nil, &list)
	if len(list.Approvals) != 1 || list.Approvals[0].DecidedBy != "tenant:alice" {
		t.Errorf("approved = %+v, want one decided by tenant:alice (X-Actor)", list.Approvals)
	}
	if e.wrote.Load() != 1 || e.sent.Load() != 1 || len(e.llm.Requests()) != 1 {
		t.Errorf("handlers ran %d/%d times with %d model requests, want 1/1/1", e.wrote.Load(), e.sent.Load(), len(e.llm.Requests()))
	}

	var steps struct{ Steps []struct{ Type string } }
	e.call(tok, "GET", "/v1/agents/"+ag.ID+"/steps", nil, &steps)
	var types []string
	for _, s := range steps.Steps {
		types = append(types, s.Type)
	}
	if got := strings.Join(types, ","); got != "user,execute_js,suspend,resume,execute_js_result,response" {
		t.Errorf("steps = %s", got)
	}
}

func TestInputFlow(t *testing.T) {
	e := newEnv(t, true, 0, fakellm.Script(`const v = ask({type: "text", message: "name?"}); answer("hello " + v)`))
	tok := e.tokenA
	e.define(tok, "d")
	ag := e.start(tok, "d", "go")
	if w := e.waitStatus(tok, ag.ID, "waiting"); w.WaitingReason != "input" {
		t.Fatalf("waiting for %q", w.WaitingReason)
	}
	if code := e.call(tok, "POST", "/v1/agents/"+ag.ID+"/input", map[string]any{"input_id": "00000000-0000-0000-0000-000000000000", "value": "x"}, nil); code != 404 {
		t.Errorf("answer to an unknown input id = %d, want 404", code)
	}
	if code := e.call(tok, "POST", "/v1/agents/"+ag.ID+"/input", map[string]any{"value": "world"}, nil, "X-Actor", "bob"); code != 200 {
		t.Fatalf("answer = %d", code)
	}
	e.waitStatus(tok, ag.ID, "completed")
	var steps struct {
		Steps []struct{ Type, Content string }
	}
	e.call(tok, "GET", "/v1/agents/"+ag.ID+"/steps", nil, &steps)
	if last := steps.Steps[len(steps.Steps)-1]; last.Type != "response" || !strings.Contains(last.Content, "hello world") {
		t.Errorf("last step = %+v", last)
	}
}

func TestStreamReplayAndLive(t *testing.T) {
	e := newEnv(t, true, 0, fakellm.Script(writeThenSend))
	tok := e.tokenA
	e.define(tok, "d", "countWrite", "countSend")
	ag := e.start(tok, "d", "go")
	e.waitStatus(tok, ag.ID, "waiting")

	// A late reader gets what happened from the table, in order, with ids.
	s := e.open(tok, ag.ID, "")
	seen := s.until(t, "the approval", isEvent("approval"))
	var ids []int64
	var types []string
	for _, f := range seen {
		ids = append(ids, f.ID)
		types = append(types, f.Event)
		if f.Data.Type != f.Event {
			t.Errorf("frame %d: event %q carries data type %q", f.ID, f.Event, f.Data.Type)
		}
	}
	for i := 1; i < len(ids); i++ {
		if ids[i] <= ids[i-1] {
			t.Fatalf("ids not increasing: %v", ids)
		}
	}
	if !contains(types, "user") || !contains(types, "execute_js") || !contains(types, "suspend") {
		t.Fatalf("replay missed steps: %v", types)
	}
	if seen[0].Data.Type == "user" && seen[0].Data.Content != "go" {
		t.Errorf("user frame content %q", seen[0].Data.Content)
	}

	// Live: the decision made after the stream is open arrives on it.
	var list struct{ Approvals []struct{ ID string } }
	e.call(tok, "GET", "/v1/approvals?status=pending", nil, &list)
	e.call(tok, "POST", "/v1/approvals/"+list.Approvals[0].ID, map[string]bool{"approve": true}, nil)
	live := s.until(t, "the response", isEvent("response"))
	if last := live[len(live)-1]; !strings.Contains(last.Data.Content, "sent") {
		t.Errorf("response frame = %+v", last.Data)
	}
	lastID := live[len(live)-1].ID
	s.until(t, "completed status", isStatus("completed"))
	s.cancel()

	// Reconnecting with Last-Event-ID replays only what came after it.
	cut := seen[len(seen)-1].ID
	again := e.open(tok, ag.ID, strconv.FormatInt(cut, 10))
	got := again.until(t, "the response again", isEvent("response"))
	for _, f := range got {
		if f.ID <= cut {
			t.Errorf("replay from %d repeated frame %d (%s)", cut, f.ID, f.Event)
		}
	}
	if got[len(got)-1].ID != lastID {
		t.Errorf("replayed response id %d, want %d", got[len(got)-1].ID, lastID)
	}
	again.cancel()

	if code := e.call(tok, "GET", "/v1/agents/"+ag.ID+"/stream", nil, nil, "Last-Event-ID", "abc"); code != 400 {
		t.Errorf("bad Last-Event-ID = %d, want 400", code)
	}
}

func TestStreamDeliversLiveEventsAndHeartbeats(t *testing.T) {
	e := newEnv(t, false, 100*time.Millisecond)
	tok := e.tokenA
	e.define(tok, "d")
	ag := e.start(tok, "d", "hi")
	s := e.open(tok, ag.ID, "")
	s.until(t, "the start status", isStatus("running"))

	// Nothing is happening, so the only thing on the wire is the heartbeat.
	select {
	case c := <-s.comments:
		if !strings.Contains(c, "heartbeat") {
			t.Errorf("comment %q", c)
		}
	case <-time.After(wait):
		t.Fatal("no heartbeat on an idle stream")
	}

	if err := e.eng.Pause(context.Background(), e.tenA.ID, ag.ID); err != nil {
		t.Fatal(err)
	}
	s.until(t, "the live pause", isStatus("paused"))
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// A listener that loses its connection must come back and wake the streams:
// an event notified while it was away is never delivered, and the heartbeat
// is set so long here that only the hub's reconnect can find it.
func TestHubReconnects(t *testing.T) {
	e := newEnv(t, false, time.Hour)
	tok := e.tokenA
	e.define(tok, "d")
	ag := e.start(tok, "d", "hi")
	s := e.open(tok, ag.ID, "")
	s.until(t, "the start status", isStatus("running"))

	var killed int
	err := e.pool.QueryRow(context.Background(),
		`SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity
		 WHERE datname = current_database() AND query LIKE 'LISTEN workflow_events%'`).Scan(&killed)
	if err != nil || killed != 1 {
		t.Fatalf("terminated %d listeners, %v; want 1", killed, err)
	}
	if err := e.eng.Pause(context.Background(), e.tenA.ID, ag.ID); err != nil {
		t.Fatal(err)
	}
	s.until(t, "the pause after the reconnect", isStatus("paused"))
}
