package scenario

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
)

func parseScn(t *testing.T, src string) *Scenario {
	t.Helper()
	s, err := Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// call builds a sandbox.Call; Call's context fields are unexported but the
// Answerer only reads Name and Args.
func call(name string, args ...any) sandbox.Call { return sandbox.Call{Name: name, Args: args} }

func ask(a *Answerer, c sandbox.Call) (any, bool, error) {
	return a.Answer(context.Background(), c, nil)
}

const answerBase = "name: t\nagent: a\ninput: hi\n"

func TestAnswererReturnsAndError(t *testing.T) {
	a := NewAnswerer(parseScn(t, answerBase+`
functions:
  lookup: { returns: { id: "K-7", n: 2 } }
  nothing: { returns: null }
  boom: { error: "Kunde gesperrt" }
`))
	got, ok, err := ask(a, call("lookup"))
	if err != nil || !ok || !reflect.DeepEqual(got, map[string]any{"id": "K-7", "n": float64(2)}) {
		t.Fatalf("lookup = %v %v %v", got, ok, err)
	}
	// Every call gets the same answer.
	if _, ok, _ := ask(a, call("lookup")); !ok {
		t.Fatal("second call unanswered")
	}
	if got, ok, err := ask(a, call("nothing")); got != nil || !ok || err != nil {
		t.Fatalf("null = %v %v %v", got, ok, err)
	}
	if _, ok, err := ask(a, call("boom")); !ok || err == nil || err.Error() != "Kunde gesperrt" {
		t.Fatalf("boom = %v %v", ok, err)
	}
	if _, ok, err := ask(a, call("unknown")); ok || !errors.Is(err, sandbox.ErrNoSimulation) {
		t.Fatalf("unknown = %v %v; want no answer", ok, err)
	}
}

func TestAnswererSequenceFailsClosedPastEnd(t *testing.T) {
	a := NewAnswerer(parseScn(t, answerBase+`
functions:
  createInvoice: { sequence: [ { returns: { id: R-1 } }, { error: gesperrt } ] }
`))
	r, ok, _ := ask(a, call("createInvoice"))
	if !ok || r.(map[string]any)["id"] != "R-1" {
		t.Fatalf("first = %v %v", r, ok)
	}
	if _, ok, err := ask(a, call("createInvoice")); !ok || err == nil || err.Error() != "gesperrt" {
		t.Fatalf("second = %v %v", ok, err)
	}
	for i := 0; i < 3; i++ {
		res, ok, err := ask(a, call("createInvoice"))
		if ok || res != nil || !errors.Is(err, sandbox.ErrNoSimulation) {
			t.Fatalf("past the end answered: %v %v %v", res, ok, err)
		}
	}
}

func TestAnswererWhenSubsetMatching(t *testing.T) {
	a := NewAnswerer(parseScn(t, answerBase+`
functions:
  fetch:
    when:
      - { args: ["https://a.test/x"], returns: { status: 200 } }
      - { args: [ "https://b.test", { method: POST } ], returns: { status: 201 } }
`))
	if r, ok, _ := ask(a, call("fetch", "https://a.test/x", map[string]any{"extra": 1})); !ok || r.(map[string]any)["status"] != float64(200) {
		t.Fatalf("extra args must not prevent a match: %v %v", r, ok)
	}
	if r, ok, _ := ask(a, call("fetch", "https://b.test", map[string]any{"method": "POST", "body": "x"})); !ok || r.(map[string]any)["status"] != float64(201) {
		t.Fatalf("object subset: %v %v", r, ok)
	}
	for _, c := range []sandbox.Call{
		call("fetch", "https://other.test"),
		call("fetch", "https://b.test", map[string]any{"method": "GET"}),
		call("fetch", "https://b.test"), // fewer args than wanted
		call("fetch"),
	} {
		if r, ok, err := ask(a, c); ok || r != nil || !errors.Is(err, sandbox.ErrNoSimulation) {
			t.Fatalf("%v answered: %v %v %v", c.Args, r, ok, err)
		}
	}
}

// Calls that match no `when` must not consume anything, and calls the cache
// replays never get here; the Answerer counts only what it is asked.
func TestAnswererSequenceCountsOnlyConsultations(t *testing.T) {
	a := NewAnswerer(parseScn(t, answerBase+`
functions:
  f: { sequence: [ { returns: 1 }, { returns: 2 } ] }
`))
	ask(a, call("other"))
	ask(a, call("f"))
	r, _, _ := ask(a, call("f"))
	if r != float64(2) {
		t.Fatalf("second consultation = %v", r)
	}
}

func TestAnswererUnused(t *testing.T) {
	a := NewAnswerer(parseScn(t, answerBase+`
functions:
  used: { returns: 1 }
  never: { returns: 1 }
  seq: { sequence: [ { returns: 1 }, { returns: 2 } ] }
  w: { when: [ { args: [1], returns: 1 }, { args: [2], returns: 2 } ] }
answers:
  approvals: { a: approve, b: approve, c: [approve, deny] }
  ask: [ x, y ]
`))
	ask(a, call("used"))
	ask(a, call("seq"))
	ask(a, call("w", float64(2)))
	a.NextApproval("a")
	a.NextApproval("c")
	a.NextAsk("q")
	want := []string{"answers.approvals.b", "answers.approvals.c[1]", "answers.ask[1]",
		"functions.never", "functions.seq.sequence[1]", "functions.w.when[0]"}
	if got := a.Unused(); !reflect.DeepEqual(got, want) {
		t.Fatalf("unused = %v\nwant     %v", got, want)
	}
}

func TestNextApproval(t *testing.T) {
	a := NewAnswerer(parseScn(t, answerBase+`
answers:
  approvals:
    once: approve
    seq: [ approve, { decision: deny, reason: no } ]
`))
	for i := 0; i < 3; i++ {
		if r, ok := a.NextApproval("once"); !ok || r.Decision != DecisionApprove {
			t.Fatalf("repeat form, call %d = %v %v", i, r, ok)
		}
	}
	if r, ok := a.NextApproval("seq"); !ok || r.Decision != DecisionApprove {
		t.Fatalf("seq 1 = %v %v", r, ok)
	}
	if r, ok := a.NextApproval("seq"); !ok || r.Decision != DecisionDeny || r.Reason != "no" {
		t.Fatalf("seq 2 = %v %v", r, ok)
	}
	// Past the end the approval must stay unanswered, not repeat the last one.
	for i := 0; i < 2; i++ {
		if r, ok := a.NextApproval("seq"); ok {
			t.Fatalf("seq past end answered: %v", r)
		}
	}
	if _, ok := a.NextApproval("missing"); ok {
		t.Fatal("unlisted function answered")
	}
}

func TestNextAsk(t *testing.T) {
	a := NewAnswerer(parseScn(t, answerBase+`
answers:
  ask: [ "Ja", { match: Buchhaltung, answer: true }, { match: Name, answer: "Müller" } ]
`))
	if r, ok := a.NextAsk("anything"); !ok || string(r) != `"Ja"` {
		t.Fatalf("first = %s %v", r, ok)
	}
	// The next entry wants "Buchhaltung"; a different question must neither
	// get it nor use it up.
	if r, ok := a.NextAsk("Wie ist der Name?"); ok {
		t.Fatalf("mismatch answered: %s", r)
	}
	if r, ok := a.NextAsk("Soll die Buchhaltung kopiert werden?"); !ok || string(r) != "true" {
		t.Fatalf("second = %s %v", r, ok)
	}
	if r, ok := a.NextAsk("Name?"); !ok || string(r) != `"Müller"` {
		t.Fatalf("third = %s %v", r, ok)
	}
	if r, ok := a.NextAsk("more"); ok {
		t.Fatalf("past end answered: %s", r)
	}
}

func TestAnswererConcurrent(t *testing.T) {
	a := NewAnswerer(parseScn(t, answerBase+"functions:\n  f: { sequence: [ {returns: 1}, {returns: 2}, {returns: 3}, {returns: 4} ] }\n"))
	var wg sync.WaitGroup
	var mu sync.Mutex
	answered := 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, ok, _ := ask(a, call("f")); ok {
				mu.Lock()
				answered++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if answered != 4 {
		t.Fatalf("answered %d, want exactly the 4 in the sequence", answered)
	}
}

func TestScriptedLLM(t *testing.T) {
	l := NewScriptedLLM([]LLMReply{{Script: `answer(1)`}, {Text: "prose"}})
	ctx := context.Background()
	r, err := l.Complete(ctx, llm.CompletionRequest{})
	if err != nil || r.Content != "```javascript\nanswer(1)\n```" || r.InputTokens != 0 || r.OutputTokens != 0 {
		t.Fatalf("first = %+v %v", r, err)
	}
	var chunks []string
	r, err = l.Stream(ctx, llm.CompletionRequest{}, func(c string) { chunks = append(chunks, c) })
	if err != nil || r.Content != "prose" || !reflect.DeepEqual(chunks, []string{"prose"}) {
		t.Fatalf("stream = %+v %v %v", r, err, chunks)
	}
	if l.Calls() != 2 {
		t.Fatalf("calls = %d", l.Calls())
	}
	for i := 0; i < 2; i++ {
		if r, err := l.Complete(ctx, llm.CompletionRequest{}); !errors.Is(err, ErrOutOfReplies) || r.Content != "" {
			t.Fatalf("exhausted = %+v %v", r, err)
		}
	}
	called := false
	if _, err := l.Stream(ctx, llm.CompletionRequest{}, func(string) { called = true }); !errors.Is(err, ErrOutOfReplies) || called {
		t.Fatalf("exhausted stream = %v called=%v", err, called)
	}
	if l.Calls() != 2 {
		t.Fatal("a refused call counted as served")
	}
	// A nil onChunk is allowed by the llm.Client contract.
	if _, err := NewScriptedLLM([]LLMReply{{Text: "x"}}).Stream(ctx, llm.CompletionRequest{}, nil); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := NewScriptedLLM([]LLMReply{{Text: "x"}}).Complete(cctx, llm.CompletionRequest{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx = %v", err)
	}
	var _ llm.Client = l
}

func TestClockOnlyForward(t *testing.T) {
	start := time.Date(2026, 3, 2, 9, 0, 0, 0, time.FixedZone("x", 3600))
	c := NewClock(start)
	if !c.Now().Equal(start) || c.Now().Location() != time.UTC {
		t.Fatalf("now = %v", c.Now())
	}
	c.Advance(48 * time.Hour)
	want := start.Add(48 * time.Hour)
	if !c.Now().Equal(want) {
		t.Fatalf("after advance = %v", c.Now())
	}
	c.Advance(-time.Hour)
	c.Advance(0)
	if !c.Now().Equal(want) {
		t.Fatalf("clock moved backwards: %v", c.Now())
	}
}
