package agentloop_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentloopmem"
	"github.com/mind-vm/thinking-core/llm"
)

func scriptCheckLoop(check func(string) error, steps *agentloopmem.StepStore, resps ...llm.CompletionResponse) agentloop.Loop {
	return agentloop.New(agentloop.Config{
		LLM:            newFakeLLM("fake", resps...),
		Sessions:       agentloopmem.NewSessionStore(nil),
		Steps:          steps,
		SandboxBuilder: emptyBuilder{},
		ScriptCheck:    check,
	})
}

func js(code string) llm.CompletionResponse {
	return llm.CompletionResponse{Content: "```javascript\n" + code + "\n```", Model: "m"}
}

func resultSteps(steps *agentloopmem.StepStore) []agentloop.RunStep {
	var out []agentloop.RunStep
	for _, s := range steps.All("s1") {
		if s.StepType == "execute_js_result" {
			out = append(out, s)
		}
	}
	return out
}

// A rejected script must not run at all, and the model must read why on its
// next turn so it can fix the script instead of guessing.
func TestScriptCheck_RejectsWithoutRunning(t *testing.T) {
	steps := agentloopmem.NewStepStore()
	check := func(code string) error {
		if strings.Contains(code, "forbidden") {
			return errors.New("no forbidden words")
		}
		return nil
	}
	loop := scriptCheckLoop(check, steps,
		js("state.ran = true; log('forbidden')"),
		js("log(String(state.ran))"),
		llm.CompletionResponse{Content: "DONE\nok", Model: "m"},
	)
	if _, err := loop.Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "go"}); err != nil {
		t.Fatal(err)
	}
	res := resultSteps(steps)
	if len(res) < 2 {
		t.Fatalf("got %d result steps", len(res))
	}
	if !strings.Contains(res[0].Content, "Error: script check: no forbidden words") {
		t.Errorf("first result = %q", res[0].Content)
	}
	if !strings.Contains(res[0].Content, "state is unchanged") {
		t.Errorf("first result lacks the unchanged-state note: %q", res[0].Content)
	}
	if !strings.Contains(res[1].Content, "undefined") {
		t.Errorf("rejected script ran: second result = %q", res[1].Content)
	}
}

func TestScriptCheck_SameErrorNotice(t *testing.T) {
	steps := agentloopmem.NewStepStore()
	check := func(string) error { return errors.New("nope") }
	loop := scriptCheckLoop(check, steps,
		js("log(1)"), js("log(2)"),
		llm.CompletionResponse{Content: "DONE\nok", Model: "m"},
	)
	_, _ = loop.Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "go"})
	res := resultSteps(steps)
	if len(res) < 2 || !strings.Contains(res[1].Content, "same error") {
		t.Fatalf("results = %+v", res)
	}
}

// With no check configured nothing changes.
func TestScriptCheck_NilRunsEverything(t *testing.T) {
	steps := agentloopmem.NewStepStore()
	loop := scriptCheckLoop(nil, steps, js("log('ok')"), llm.CompletionResponse{Content: "DONE\nok", Model: "m"})
	if _, err := loop.Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "go"}); err != nil {
		t.Fatal(err)
	}
	if res := resultSteps(steps); len(res) != 1 || !strings.Contains(res[0].Content, "ok") {
		t.Fatalf("results = %+v", res)
	}
}

// A check parses the script, and raw text blocks are no JavaScript.
func TestScriptCheck_ReadsRawTextAsAString(t *testing.T) {
	var saw string
	loop := scriptCheckLoop(func(code string) error { saw = code; return nil }, agentloopmem.NewStepStore(),
		js("state.s = <<<END\na `b`\nEND\n;"),
		llm.CompletionResponse{Content: "DONE\nok", Model: "m"},
	)
	if _, err := loop.Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "go"}); err != nil {
		t.Fatal(err)
	}
	if want := "state.s = \"a `b`\\n\"\n\n\n;"; strings.TrimSpace(saw) != want {
		t.Errorf("the check read %q, want %q", saw, want)
	}
}
