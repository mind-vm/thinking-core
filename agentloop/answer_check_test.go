package agentloop_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/llm"
)

func runChecked(t *testing.T, cfg agentloop.Config, resps ...llm.CompletionResponse) (agentloop.RunResult, *fakeLLM, []agentloop.RunEvent) {
	t.Helper()
	fake := newFakeLLM("fake", resps...)
	sessions := newMemorySessions()
	sessions.put("s1", agentloop.Session{ID: "s1"})
	cfg.LLM, cfg.Sessions, cfg.Steps, cfg.SandboxBuilder = fake, sessions, newMemorySteps(), dataBuilder{}
	onEvent, events := collectEvents()
	res, err := agentloop.New(cfg).Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "report", OnEvent: onEvent})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	return res, fake, events()
}

func lastUser(f *fakeLLM, call int) string {
	m := f.Calls()[call].Messages
	return m[len(m)-1].Content
}

func warnings(evs []agentloop.RunEvent) (out []string) {
	for _, e := range evs {
		if e.Type == "warning" {
			out = append(out, e.Content)
		}
	}
	return
}

func rejectUntil(want string) func(context.Context, agentloop.AnswerCheckInput) (string, error) {
	return func(_ context.Context, in agentloop.AnswerCheckInput) (string, error) {
		if in.Answer == want {
			return "", nil
		}
		return "revenue must be 42", nil
	}
}

func TestAnswerCheck_HintSendsRunBackOnce(t *testing.T) {
	res, fake, evs := runChecked(t, agentloop.Config{AnswerCheck: rejectUntil("Revenue was 42.")},
		script(`answer("Revenue was 40.")`),
		script(`answer("Revenue was 42.")`),
	)
	if res.FinalText != "Revenue was 42." || len(fake.Calls()) != 2 {
		t.Fatalf("final = %q after %d calls", res.FinalText, len(fake.Calls()))
	}
	n := lastUser(fake, 1)
	if !strings.Contains(n, "application checked your answer") || !strings.Contains(n, "revenue must be 42") {
		t.Errorf("second turn lacks the notice and hint:\n%s", n)
	}
	if len(res.AnswerWarnings) != 0 || len(warnings(evs)) != 0 {
		t.Errorf("a fixed answer should warn nothing: %v", res.AnswerWarnings)
	}
}

func TestAnswerCheck_ReceivesRequestStateAndLogs(t *testing.T) {
	var got agentloop.AnswerCheckInput
	cfg := agentloop.Config{AnswerCheck: func(_ context.Context, in agentloop.AnswerCheckInput) (string, error) {
		got = in
		return "", nil
	}}
	runChecked(t, cfg, script(`state.n = 7; answer("n")`))
	if got.Request.SessionID != "s1" || got.Answer != "n" || !strings.Contains(string(got.State), `"n":7`) {
		t.Errorf("input = %+v state=%s", got, got.State)
	}
}

func TestAnswerCheck_LimitReachedAcceptsWithWarning(t *testing.T) {
	res, fake, evs := runChecked(t, agentloop.Config{AnswerCheck: rejectUntil("never")},
		script(`answer("a")`), script(`answer("b")`), script(`answer("c")`),
	)
	if res.FinalText != "b" || len(fake.Calls()) != 2 {
		t.Fatalf("final = %q after %d calls, want b after the one allowed correction", res.FinalText, len(fake.Calls()))
	}
	if len(res.AnswerWarnings) != 1 || !strings.Contains(res.AnswerWarnings[0], "revenue must be 42") {
		t.Errorf("AnswerWarnings = %v", res.AnswerWarnings)
	}
	if w := warnings(evs); len(w) != 1 || w[0] != res.AnswerWarnings[0] {
		t.Errorf("warning events = %v", w)
	}
}

func TestAnswerCheck_CheckerErrorAcceptsWithWarning(t *testing.T) {
	cfg := agentloop.Config{AnswerCheck: func(context.Context, agentloop.AnswerCheckInput) (string, error) {
		return "ignored hint", errors.New("db down")
	}}
	res, fake, evs := runChecked(t, cfg, script(`answer("a")`))
	if res.FinalText != "a" || len(fake.Calls()) != 1 {
		t.Fatalf("final = %q after %d calls", res.FinalText, len(fake.Calls()))
	}
	if len(res.AnswerWarnings) != 1 || !strings.Contains(res.AnswerWarnings[0], "db down") || len(warnings(evs)) != 1 {
		t.Errorf("warnings = %v / %v", res.AnswerWarnings, warnings(evs))
	}
}

func TestAnswerCheck_UnlimitedIsBoundedByMaxIterations(t *testing.T) {
	cfg := agentloop.Config{AnswerCheck: rejectUntil("never"), MaxAnswerCorrections: -1, MaxIterations: 3}
	res, fake, _ := runChecked(t, cfg, script(`answer("a")`), script(`answer("b")`), script(`answer("c")`), script(`answer("d")`))
	if len(fake.Calls()) != 3 || res.FinalText != "c" {
		t.Fatalf("calls = %d final = %q, want 3 and c", len(fake.Calls()), res.FinalText)
	}
	if len(res.AnswerWarnings) != 1 {
		t.Errorf("the last answer has no turn left to be corrected in; want one warning, got %v", res.AnswerWarnings)
	}
}

func TestAnswerCheck_HeldAnswerRuleRunsFirst(t *testing.T) {
	calls := 0
	cfg := agentloop.Config{AnswerCheck: func(context.Context, agentloop.AnswerCheckInput) (string, error) {
		calls++
		return "", nil
	}}
	res, _, _ := runChecked(t, cfg, script(`log("x"); answer("held")`), script(`answer("ok")`))
	if calls != 1 || res.FinalText != "ok" {
		t.Errorf("checker calls = %d final = %q; a held answer must not reach the checker", calls, res.FinalText)
	}
}

func TestAnswerCheck_NilIsUnchanged(t *testing.T) {
	res, fake, _ := runChecked(t, agentloop.Config{}, script(`answer("a")`))
	if res.FinalText != "a" || len(fake.Calls()) != 1 || res.AnswerWarnings != nil {
		t.Errorf("final = %q calls = %d", res.FinalText, len(fake.Calls()))
	}
}
