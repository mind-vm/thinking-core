package api_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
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
