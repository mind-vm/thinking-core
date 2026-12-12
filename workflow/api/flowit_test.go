package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/examples/rechnungsfreigabe/host"
	"github.com/mind-vm/thinking-core/workflow/flowstate"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

// rawFrame is a block of the stream exactly as it came on the wire, so the
// test can see lines a parser would swallow (an `event:` line).
type rawFrame struct {
	lines []string
	msg   flowstate.RunMessage
}

func openFlowit(t *testing.T, e *env, token, id, query string) (<-chan rawFrame, *http.Response) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", e.srv.URL+"/v1/workflows/instances/"+id+"/flowit"+query, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, resp
	}
	out := make(chan rawFrame, 512)
	go func() {
		defer close(out)
		sc := bufio.NewScanner(resp.Body)
		var f rawFrame
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				if len(f.lines) > 0 {
					out <- f
				}
				f = rawFrame{}
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue // heartbeat
			}
			f.lines = append(f.lines, line)
			if d, ok := strings.CutPrefix(line, "data: "); ok {
				_ = json.Unmarshal([]byte(d), &f.msg)
			}
		}
	}()
	return out, resp
}

func nextUntil(t *testing.T, ch <-chan rawFrame, what string, seen *[]rawFrame, match func(flowstate.RunMessage) bool) {
	t.Helper()
	timeout := time.After(30 * time.Second)
	for {
		select {
		case f, ok := <-ch:
			if !ok {
				t.Fatalf("stream closed before %s", what)
			}
			*seen = append(*seen, f)
			if match(f.msg) {
				return
			}
		case <-timeout:
			t.Fatalf("timed out waiting for %s; saw %d frames", what, len(*seen))
		}
	}
}

// The lead example as a Flowit client sees it: opens with run.start, shows the
// run up to the question to finance while it waits, follows it through the
// approvals and closes with run.end, and what it sends is what a strict
// client would accept.
func TestFlowitStreamOfTheLeadExample(t *testing.T) {
	e := newEnvWith(t, func(o *workflow.Options) {
		caps, effects := host.New(host.Backend{})
		for n, c := range caps {
			o.Capabilities[n] = c
		}
		o.Effects = effects
	}, true, 200*time.Millisecond,
		fakellm.Script(`answer('{"kunde":"ACME","betrag":25000,"email":"buchhaltung@acme.example"}')`),
		fakellm.Script(`answer('{"text":"Guten Tag, anbei die Rechnung."}')`),
	)
	putLead(t, e)
	tok := e.tokenA
	var a struct{ ID string }
	if c := e.call(tok, "POST", "/v1/agents", map[string]any{"definition": "rechnungsfreigabe",
		"input": map[string]any{"auftrag": "Rechnung für ACME über 25000 EUR", "mahnfrist": 50}}, &a); c != http.StatusCreated {
		t.Fatalf("POST agent = %d", c)
	}

	// Not found: another tenant's instance and a missing one.
	if _, resp := openFlowit(t, e, e.tokenB, a.ID, ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("another tenant = %d", resp.StatusCode)
	}
	if _, resp := openFlowit(t, e, tok, "00000000-0000-4000-8000-000000000000", ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("missing = %d", resp.StatusCode)
	}

	ch, resp := openFlowit(t, e, tok, a.ID, "?runId=run-42")
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	var seen []rawFrame
	nextUntil(t, ch, "the finance approval running", &seen, func(m flowstate.RunMessage) bool {
		return m.Type == flowstate.TypeNodeStatus && m.ID == "prüfung/approval:finance" && m.Status == flowstate.StatusRunning
	})
	if seen[0].msg.Type != flowstate.TypeRunStart {
		t.Errorf("first message = %+v, want run.start", seen[0].msg)
	}

	// Grant, and approve every mail the run holds, until the stream ends.
	done := make(chan struct{})
	go func() {
		defer close(done)
		fin := e.principal("fiona", "finance")
		for {
			select {
			case <-time.After(100 * time.Millisecond):
			case <-t.Context().Done():
				return
			}
			var list struct{ Approvals []struct{ ID, Role string } }
			e.call(tok, "GET", "/v1/approvals?status=pending", nil, &list)
			for _, p := range list.Approvals {
				who := tok
				if p.Role == "finance" {
					who = fin
				}
				e.call(who, "POST", "/v1/approvals/"+p.ID, map[string]bool{"approve": true}, nil)
			}
			var ag struct{ Status string }
			e.call(tok, "GET", "/v1/agents/"+a.ID, nil, &ag)
			if ag.Status == "completed" {
				return
			}
		}
	}()
	nextUntil(t, ch, "run.end", &seen, func(m flowstate.RunMessage) bool { return m.Type == flowstate.TypeRunEnd })
	if _, open := <-ch; open {
		t.Error("the stream stayed open after run.end")
	}
	<-done

	edges := map[string]string{}
	var lastID int
	for i, f := range seen {
		// Exactly an id line and a data line: an `event:` line would send
		// the frame to a named listener and never to onmessage.
		if len(f.lines) != 2 || !strings.HasPrefix(f.lines[0], "id: ") || !strings.HasPrefix(f.lines[1], "data: ") {
			t.Fatalf("frame %d is %q, want id and data lines only", i, f.lines)
		}
		if err := f.msg.Valid(); err != nil {
			t.Errorf("frame %d: %v: %+v", i, err, f.msg)
		}
		if f.msg.RunID != "run-42" {
			t.Errorf("frame %d runId = %q", i, f.msg.RunID)
		}
		if n := i + 1; f.lines[0] != "id: "+itoa(n) {
			t.Errorf("frame %d has %q", i, f.lines[0])
		}
		lastID = i
		if f.msg.Type == flowstate.TypeEdgeStatus {
			edges[f.msg.ID] = f.msg.Status
		}
	}
	if last := seen[lastID].msg; last.Type != flowstate.TypeRunEnd {
		t.Errorf("last = %+v", last)
	}
	for id, s := range edges {
		if s == flowstate.EdgeActive {
			t.Errorf("edge %s is still active at the end", id)
		}
	}
	if edges["prüfung/approval:finance#approved->rechnung/stage:rechnung"] != flowstate.EdgeDone {
		t.Errorf("the approved edge never completed: %v", edges)
	}
	// What the client holds at run.end, by the runner's own rule (a node that
	// still runs or waits when the run ends becomes skipped), is what the
	// instance settles to: the last mail was still queued when the status
	// turned completed.
	client := map[string]string{}
	for _, f := range seen {
		if f.msg.Type == flowstate.TypeNodeStatus {
			client[f.msg.ID] = f.msg.Status
		}
	}
	for id, st := range client {
		if st == flowstate.StatusRunning || st == flowstate.StatusQueued {
			client[id] = flowstate.StatusSkipped
		}
	}
	if client["versand/effect:notify"] != flowstate.StatusDone {
		t.Errorf("the final notify is %q at run.end, want done", client["versand/effect:notify"])
	}
	final, _ := flowState(t, e, tok, a.ID)
	for id, n := range final.Nodes {
		got := client[id]
		if got == "" {
			got = flowstate.StatusIdle
		}
		if got != n.Status {
			t.Errorf("%s: client %q, settled state %q", id, got, n.Status)
		}
	}
	// Ordered: the question was shown before the stage behind it.
	at := map[string]int{}
	for i, f := range seen {
		if f.msg.Type == flowstate.TypeNodeStatus {
			key := f.msg.ID + "=" + f.msg.Status
			if _, ok := at[key]; !ok {
				at[key] = i
			}
		}
	}
	if at["prüfung/approval:finance=running"] > at["prüfung/approval:finance=done"] ||
		at["prüfung/approval:finance=done"] > at["rechnung/stage:rechnung=done"] {
		t.Errorf("out of order: %v", at)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func putWF(t *testing.T, e *env, id, code string) {
	t.Helper()
	var out map[string]any
	if c := e.call(e.tokenA, "PUT", "/v1/definitions/"+id, map[string]any{"kind": "workflow", "code": code}, &out); c != http.StatusCreated {
		t.Fatalf("PUT %s = %d %v", id, c, out)
	}
}

func startWF(t *testing.T, e *env, def string) string {
	t.Helper()
	var a struct{ ID string }
	if c := e.call(e.tokenA, "POST", "/v1/agents", map[string]any{"definition": def, "input": 1}, &a); c != http.StatusCreated {
		t.Fatalf("POST agent = %d", c)
	}
	return a.ID
}

// drain reads to the end of the stream and returns what came, failing if the
// server does not close it.
func drain(t *testing.T, ch <-chan rawFrame) []rawFrame {
	t.Helper()
	var out []rawFrame
	timeout := time.After(30 * time.Second)
	for {
		select {
		case f, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, f)
		case <-timeout:
			t.Fatalf("the stream did not close; saw %d frames", len(out))
		}
	}
}

func TestFlowitStreamOfAFailedInstance(t *testing.T) {
	e := newEnv(t, true, 100*time.Millisecond)
	putWF(t, e, "boom", "stage(\"one\");\nthrow new Error(\"kaputt\");")
	id := startWF(t, e, "boom")
	e.waitStatus(e.tokenA, id, "failed")

	ch, _ := openFlowit(t, e, e.tokenA, id, "")
	frames := drain(t, ch)
	last := frames[len(frames)-1].msg
	var errNodes []string
	for _, f := range frames {
		if err := f.msg.Valid(); err != nil {
			t.Errorf("%v: %+v", err, f.msg)
		}
		if f.msg.Type == flowstate.TypeNodeStatus && f.msg.Status == flowstate.StatusError {
			errNodes = append(errNodes, f.msg.ID)
		}
	}
	if len(errNodes) == 0 {
		t.Fatalf("no node in error: %+v", frames)
	}
	want := "failed: " + strings.Join(errNodes, ", ")
	if last.Type != flowstate.TypeRunError || last.Message != want {
		t.Errorf("last = %+v, want run.error %q", last, want)
	}
	for _, f := range frames[:len(frames)-1] {
		if f.msg.Type == flowstate.TypeRunEnd || f.msg.Type == flowstate.TypeRunError {
			t.Errorf("terminal message before the last: %+v", f.msg)
		}
	}
}

// A live stream sees the kill while it is open, not only a state that was
// already final when it connected.
func TestFlowitStreamOfAKilledInstance(t *testing.T) {
	e := newEnv(t, true, 100*time.Millisecond)
	putWF(t, e, "napper", "stage(\"one\");\nsleep(3600000);\nreturn 1;")
	id := startWF(t, e, "napper")
	e.waitStatus(e.tokenA, id, "sleeping")

	ch, _ := openFlowit(t, e, e.tokenA, id, "")
	var seen []rawFrame
	nextUntil(t, ch, "the first message", &seen, func(m flowstate.RunMessage) bool { return m.Type == flowstate.TypeRunStart })
	if c := e.call(e.tokenA, "POST", "/v1/agents/"+id+"/kill", map[string]bool{"hard": true}, nil); c != http.StatusOK {
		t.Fatalf("kill = %d", c)
	}
	rest := drain(t, ch)
	last := rest[len(rest)-1].msg
	if last.Type != flowstate.TypeRunError || last.Message != "stopped" {
		t.Errorf("last = %+v, want run.error stopped", last)
	}
}

func TestFlowitRefusesAPlainAgent(t *testing.T) {
	e := newEnv(t, false, 0, `{"x":1}`)
	e.define(e.tokenA, "plain")
	a := e.start(e.tokenA, "plain", "hi")
	if _, resp := openFlowit(t, e, e.tokenA, a.ID, ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("a plain agent = %d, want 404", resp.StatusCode)
	}
}

// Closing the connection ends the handler: the server's own connection
// goroutine is gone, which httptest.Server.Close would otherwise wait on.
func TestFlowitDisconnectEndsTheHandler(t *testing.T) {
	e := newEnv(t, true, time.Hour)
	putWF(t, e, "napper", "sleep(3600000);\nreturn 1;")
	id := startWF(t, e, "napper")
	e.waitStatus(e.tokenA, id, "sleeping")

	before := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", e.srv.URL+"/v1/workflows/instances/"+id+"/flowit", nil)
	req.Header.Set("Authorization", "Bearer "+e.tokenA)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(resp.Body)
	if _, err := br.ReadString('\n'); err != nil { // the handler is in its loop
		t.Fatal(err)
	}
	cancel()
	resp.Body.Close()
	http.DefaultClient.CloseIdleConnections()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if runtime.NumGoroutine() <= before {
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			t.Fatalf("goroutines %d > %d after disconnect:\n%s", runtime.NumGoroutine(), before, buf[:runtime.Stack(buf, true)])
		}
	}
}

// A continueAsNew keeps the stream open on a new run. The edge the first run
// left active cannot be cleared by a message, so it is finished instead; what
// the client shows active at the end is what the instance has active.
func TestFlowitStreamAcrossContinueAsNew(t *testing.T) {
	e := newEnv(t, true, 100*time.Millisecond)
	putWF(t, e, "again", "stage(\"eins\");\nif (when(\"erster Lauf\", input.n < 1)) {\n sleep(1500);\n return continueAsNew({ n: 1 });\n}\nstage(\"zwei\");\nsleep(3600000);\nreturn 1;")
	var a struct{ ID string }
	if c := e.call(e.tokenA, "POST", "/v1/agents", map[string]any{"definition": "again", "input": map[string]any{"n": 0}}, &a); c != http.StatusCreated {
		t.Fatalf("POST agent = %d", c)
	}
	ch, _ := openFlowit(t, e, e.tokenA, a.ID, "")
	var seen []rawFrame
	nextUntil(t, ch, "the first run waiting", &seen, func(m flowstate.RunMessage) bool {
		return m.Type == flowstate.TypeEdgeStatus && m.Status == flowstate.EdgeActive
	})
	nextUntil(t, ch, "the second run waiting", &seen, func(m flowstate.RunMessage) bool {
		return m.Type == flowstate.TypeNodeStatus && strings.HasPrefix(m.ID, "zwei/") && m.Status == flowstate.StatusRunning
	})
	client := map[string]string{}
	for _, f := range seen {
		if f.msg.Type == flowstate.TypeEdgeStatus {
			client[f.msg.ID] = f.msg.Status
		}
	}
	st := pollState(t, e, a.ID, func(s flowstate.State) bool {
		return s.Nodes["zwei/wait:1"].Status == flowstate.StatusRunning
	})
	for id, s := range client {
		if s == flowstate.EdgeActive && st.Edges[id] != flowstate.EdgeActive {
			t.Errorf("edge %s is still active on the client, the instance has %q", id, st.Edges[id])
		}
	}
}

// A browser's EventSource reconnects with Last-Event-ID; for an instance that
// is over, 204 is what makes it stop.
func TestFlowitAnswers204ToAReconnectOfAFinishedInstance(t *testing.T) {
	e := newEnv(t, true, 100*time.Millisecond)
	putWF(t, e, "done", "stage(\"one\");\nreturn 1;")
	id := startWF(t, e, "done")
	e.waitStatus(e.tokenA, id, "completed")
	get := func(lastID string) int {
		req, _ := http.NewRequest("GET", e.srv.URL+"/v1/workflows/instances/"+id+"/flowit", nil)
		req.Header.Set("Authorization", "Bearer "+e.tokenA)
		if lastID != "" {
			req.Header.Set("Last-Event-ID", lastID)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	if c := get("3"); c != http.StatusNoContent {
		t.Errorf("reconnect = %d, want 204", c)
	}
	// A first connection (no Last-Event-ID) still gets the picture.
	if c := get(""); c != http.StatusOK {
		t.Errorf("first connection = %d, want 200", c)
	}
}
