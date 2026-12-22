package tape_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentloopmem"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/llm/tape"
)

// scripted answers each call with the next reply, or the next error, in
// order, and counts how often it was asked.
type scripted struct {
	mu      sync.Mutex
	replies []llm.CompletionResponse
	errs    []error
	calls   int
}

func (s *scripted) Name() string { return "scripted" }
func (s *scripted) Complete(ctx context.Context, req llm.CompletionRequest) (llm.CompletionResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.calls
	s.calls++
	if i < len(s.errs) && s.errs[i] != nil {
		return llm.CompletionResponse{}, s.errs[i]
	}
	if i >= len(s.replies) {
		return llm.CompletionResponse{}, errors.New("scripted: out of replies")
	}
	return s.replies[i], nil
}
func (s *scripted) Stream(ctx context.Context, req llm.CompletionRequest, on func(string)) (llm.CompletionResponse, error) {
	r, err := s.Complete(ctx, req)
	if err == nil && on != nil {
		on(r.Content)
	}
	return r, err
}

func ask(text string) llm.CompletionRequest {
	return llm.CompletionRequest{Model: "m", Messages: []llm.Message{{Role: "system", Content: "be brief"}, {Role: "user", Content: text}}}
}

func load(t *testing.T, buf *bytes.Buffer) *tape.Player {
	t.Helper()
	p, err := tape.Load(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReplayAnswersWhatWasRecorded(t *testing.T) {
	live := &scripted{replies: []llm.CompletionResponse{
		{Content: "84", Model: "m-1", InputTokens: 10, OutputTokens: 2, CachedTokens: 4, FinishReason: "stop"},
		{Content: "Paris", Reasoning: "capital", ReasoningTokens: 3},
	}}
	var buf bytes.Buffer
	rec := tape.NewRecorder(live, &buf, nil)
	ctx := context.Background()
	if _, err := rec.Complete(ctx, ask("12*7?")); err != nil {
		t.Fatal(err)
	}
	if _, err := rec.Stream(ctx, ask("capital of France?"), nil); err != nil {
		t.Fatal(err)
	}
	if err := rec.Err(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(buf.String(), "\n"); got != 2 {
		t.Fatalf("tape has %d lines, want 2", got)
	}

	p := load(t, &buf)
	// Asked in the other order: concurrent ai() calls reach the client in
	// no fixed order, and each must still get its own answer.
	var chunks []string
	got, err := p.Stream(ctx, ask("capital of France?"), func(c string) { chunks = append(chunks, c) })
	if err != nil {
		t.Fatal(err)
	}
	if got.Content != "Paris" || got.Reasoning != "capital" || got.ReasoningTokens != 3 {
		t.Errorf("second recorded call replayed as %+v", got)
	}
	if len(chunks) != 1 || chunks[0] != "Paris" {
		t.Errorf("chunks = %q, want [\"Paris\"]", chunks)
	}
	got, err = p.Complete(ctx, ask("12*7?"))
	if err != nil {
		t.Fatal(err)
	}
	want := llm.CompletionResponse{Content: "84", Model: "m-1", InputTokens: 10, OutputTokens: 2, CachedTokens: 4, FinishReason: "stop"}
	if got.Content != want.Content || got.Model != want.Model || got.InputTokens != want.InputTokens ||
		got.OutputTokens != want.OutputTokens || got.CachedTokens != want.CachedTokens || got.FinishReason != want.FinishReason {
		t.Errorf("first recorded call replayed as %+v, want %+v", got, want)
	}
	if n := p.Remaining(); n != 0 {
		t.Errorf("Remaining = %d, want 0", n)
	}
	if _, err := p.Complete(ctx, ask("12*7?")); !errors.Is(err, tape.ErrExhausted) {
		t.Errorf("a third call: err = %v, want ErrExhausted", err)
	}
}

func TestReplayRefusesARequestItDidNotRecord(t *testing.T) {
	var buf bytes.Buffer
	rec := tape.NewRecorder(&scripted{replies: []llm.CompletionResponse{{Content: "84"}}}, &buf, nil)
	if _, err := rec.Complete(context.Background(), ask("What is 12*7?")); err != nil {
		t.Fatal(err)
	}

	p := load(t, &buf)
	_, err := p.Complete(context.Background(), ask("What is 12*8?"))
	var mm *tape.MismatchError
	if !errors.As(err, &mm) {
		t.Fatalf("err = %v, want *MismatchError", err)
	}
	want := `tape: request does not match recorded call 1: message 1 (user) differs at byte 11: "What is 12*8?", recorded "What is 12*7?"`
	if err.Error() != want {
		t.Errorf("err =\n  %s\nwant\n  %s", err, want)
	}
	if n := p.Remaining(); n != 1 {
		t.Errorf("a refused call was played: Remaining = %d, want 1", n)
	}

	p = load(t, &buf)
	p.Lenient = true
	got, err := p.Complete(context.Background(), ask("What is 12*8?"))
	if err != nil || got.Content != "84" {
		t.Errorf("lenient replay = %q, %v; want the next recorded answer", got.Content, err)
	}
}

func TestReplayReturnsTheRecordedUpstreamError(t *testing.T) {
	quota := &llm.StreamError{Message: "not in your plan", Type: "billing", Code: "insufficient_quota"}
	var buf bytes.Buffer
	rec := tape.NewRecorder(&scripted{errs: []error{quota}}, &buf, nil)
	if _, err := rec.Stream(context.Background(), ask("hi"), nil); err != quota {
		t.Fatalf("recorder changed the error: %v", err)
	}

	_, err := load(t, &buf).Stream(context.Background(), ask("hi"), nil)
	var se *llm.StreamError
	if !errors.As(err, &se) {
		t.Fatalf("err = %v (%T), want *llm.StreamError", err, err)
	}
	if se.Code != "insufficient_quota" || se.Message != "not in your plan" || se.Type != "billing" {
		t.Errorf("replayed upstream error = %+v", se)
	}
}

func TestRedactedTapeStillReplays(t *testing.T) {
	const secret = "sk-live-0123456789"
	redact := func(s string) string { return strings.ReplaceAll(s, secret, "[REDACTED]") }
	var buf bytes.Buffer
	rec := tape.NewRecorder(&scripted{replies: []llm.CompletionResponse{{Content: "key is " + secret}}}, &buf, redact)
	req := ask("my key is " + secret)
	if _, err := rec.Complete(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), secret) {
		t.Fatalf("the secret reached the tape:\n%s", buf.String())
	}

	got, err := load(t, &buf).Complete(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if got.Content != "key is [REDACTED]" {
		t.Errorf("replayed content = %q", got.Content)
	}
}

func TestACancelledCallIsNotRecorded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var buf bytes.Buffer
	rec := tape.NewRecorder(&scripted{errs: []error{context.Canceled}}, &buf, nil)
	if _, err := rec.Complete(ctx, ask("hi")); err == nil {
		t.Fatal("want the cancellation back")
	}
	if buf.Len() != 0 {
		t.Errorf("a call the caller gave up on was recorded: %s", buf.String())
	}
}

// The point of a tape: a whole agent run, recorded once against a model,
// runs again with no model and comes out the same.
func TestAnAgentRunReplaysFromItsTape(t *testing.T) {
	run := func(client llm.Client) agentloop.RunResult {
		t.Helper()
		loop := agentloop.New(agentloop.Config{
			LLM: client, Sessions: agentloopmem.NewSessionStore(nil), Steps: agentloopmem.NewStepStore(),
			SandboxBuilder: &agentloop.DefaultSandboxBuilder{},
		})
		res, err := loop.Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "add 2 and 3"})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	live := &scripted{replies: []llm.CompletionResponse{
		{Content: "```javascript\nstate.sum = 2 + 3; log(state.sum);\n```"},
		{Content: "```javascript\nanswer(String(state.sum));\n```"},
	}}
	var buf bytes.Buffer
	recorded := run(tape.NewRecorder(live, &buf, nil))

	p := load(t, &buf)
	replayed := run(p)
	if recorded.FinalText != "5" || replayed.FinalText != recorded.FinalText {
		t.Errorf("FinalText: recorded %q, replayed %q, want both %q", recorded.FinalText, replayed.FinalText, "5")
	}
	if n := p.Remaining(); n != 0 {
		t.Errorf("the replay stopped early: %d recorded calls unplayed", n)
	}
	if live.calls != 2 {
		t.Errorf("the live model was asked %d times, want 2 (the replay must not reach it)", live.calls)
	}
}

func TestVolatileMasksTimingsAndTimestamps(t *testing.T) {
	for in, want := range map[string]string{
		"ok  \tdemo\t0.312s":                                    "ok  \tdemo\t<t>",
		"--- FAIL: TestAdd (0.00s)":                             "--- FAIL: TestAdd (<t>)",
		"took 1m2.5s, then 850ms":                               "took <t>, then <t>",
		"at 2026-12-22T07:13:17.799049Z ready":                  "at <t> ready",
		"12:04:59 started":                                      "<t> started",
		"3 tests, 2 files, v1.2s3":                              "3 tests, 2 files, v1.2s3",
		"ok  \tbowling\t(cached)":                               "ok  \tbowling\t<t>",
		"wheel  192 Dec 22 08:41 .":                             "wheel  192 <t> .",
		"wheel  192 Mar  3  2025 old":                           "wheel  192 <t> old",
		"cart.go:8:15: undefined: x":                            "cart.go:8:15: undefined: x",
		"goroutine 25 [running]:":                               "<t> [running]:",
		"testing.tRunner.func1.2({0x1047c3a20, 0x14000126000})": "testing.tRunner.func1.2({<t>, <t>})",
		"\t/go/src/testing/testing.go:1734 +0x1a4":              "\t/go/src/testing/testing.go:1734 <t>",
		"mask := 0xff":                                          "mask := 0xff",
	} {
		if got := tape.Volatile(in); got != want {
			t.Errorf("Volatile(%q) = %q, want %q", in, got, want)
		}
	}
}

// A real coding run logs go test's timings, which differ on every run; with
// Normalize the replay still recognises the turn, without it it must not.
func TestNormalizeMatchesARunThatOnlyTookLonger(t *testing.T) {
	withOutput := func(out string) llm.CompletionRequest {
		r := ask("make the tests pass")
		r.Messages = append(r.Messages, llm.Message{Role: "assistant", Content: "```javascript\nlog(exec([\"go\",\"test\"]))\n```"}, llm.Message{Role: "user", Content: "Execution result:\nok  \tdemo\t" + out})
		return r
	}
	var buf bytes.Buffer
	rec := tape.NewRecorder(&scripted{replies: []llm.CompletionResponse{{Content: "done"}}}, &buf, nil)
	if _, err := rec.Complete(context.Background(), withOutput("0.312s")); err != nil {
		t.Fatal(err)
	}

	strict := load(t, &buf)
	if _, err := strict.Complete(context.Background(), withOutput("0.287s")); err == nil {
		t.Error("a strict replay matched a request with different text")
	}
	p := load(t, &buf)
	p.Normalize = tape.Volatile
	if got, err := p.Complete(context.Background(), withOutput("0.287s")); err != nil || got.Content != "done" {
		t.Errorf("normalized replay = %q, %v", got.Content, err)
	}
	p = load(t, &buf)
	p.Normalize = tape.Volatile
	_, err := p.Complete(context.Background(), withOutput("0.287s\nFAIL"))
	// The report names the difference that is left after normalizing, not
	// the timing it forgave.
	want := `tape: request does not match recorded call 1: message 3 (user) differs at byte 31: "esult:\nok  \tdemo\t<t>\nFAIL", recorded "esult:\nok  \tdemo\t<t>"`
	if err == nil || err.Error() != want {
		t.Errorf("err =\n  %v\nwant\n  %s", err, want)
	}
}
