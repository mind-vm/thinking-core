package agentloop_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/llm"
)

// The check sees the text, its hint reaches the model after that text, and
// the next reply is judged by the same budget: one correction.
func TestProseCheck_SendsAPlanBackOnce(t *testing.T) {
	r := toolRig(
		llm.CompletionResponse{ToolCalls: call("a", `{"code":"log(1)"}`)},
		llm.CompletionResponse{Content: "Let's implement."},
		llm.CompletionResponse{Content: "Still talking."},
	)
	r.cfg.RequireScript = true
	var seen []string
	r.cfg.ProseCheck = func(_ context.Context, in agentloop.AnswerCheckInput) (string, error) {
		seen = append(seen, in.Answer)
		return "Go on.", nil
	}
	res := r.run(t, "go")
	if res.Status != "completed" || res.FinalText != "Still talking." {
		t.Fatalf("result = %+v", res)
	}
	if want := []string{"Let's implement.", "Still talking."}; !reflect.DeepEqual(seen, want) {
		t.Errorf("checked %q, want %q", seen, want)
	}
	if len(res.AnswerWarnings) != 1 || !strings.Contains(res.AnswerWarnings[0], "Go on.") {
		t.Errorf("warnings = %q, want the unresolved hint", res.AnswerWarnings)
	}
	last := r.last()
	wantMessages(t, last[len(last)-2:], []llm.Message{
		{Role: "assistant", Content: "Let's implement."},
		{Role: "user", Content: "NOTICE: your reply called nothing and was not accepted as the final answer, so the task is still open. Go on."},
	})
}

func TestProseCheck_LeavesAnswersAndErrorsAlone(t *testing.T) {
	r := toolRig(llm.CompletionResponse{ToolCalls: call("a", `{"code":"answer('x')"}`)})
	r.cfg.ProseCheck = func(context.Context, agentloop.AnswerCheckInput) (string, error) {
		t.Error("answer() went to the prose check")
		return "", nil
	}
	r.run(t, "go")

	r = toolRig(llm.CompletionResponse{Content: "text"})
	r.cfg.ProseCheck = func(context.Context, agentloop.AnswerCheckInput) (string, error) { return "", errors.New("broken") }
	if res := r.run(t, "go"); res.FinalText != "text" || len(res.AnswerWarnings) != 1 {
		t.Errorf("a broken check: %+v", res)
	}
}

// On the last call there is no turn left to act on a hint.
func TestProseCheck_TheLastCallIsAccepted(t *testing.T) {
	r := toolRig(llm.CompletionResponse{ToolCalls: call("a", `{"code":"log(1)"}`)}, llm.CompletionResponse{Content: "text"})
	r.cfg.MaxIterations = 2
	r.cfg.ProseCheck = func(context.Context, agentloop.AnswerCheckInput) (string, error) { return "Go on.", nil }
	if res := r.run(t, "go"); res.Status != "completed" || res.FinalText != "text" {
		t.Errorf("result = %+v", res)
	}
}
