package agentloop_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentloopmem"
	"github.com/mind-vm/thinking-core/llm"
)

// runScripts runs one Run on session "s1" whose model writes script and
// then answers, and returns what the script logged.
func runScripts(t *testing.T, sessions agentloop.SessionStore, steps *agentloopmem.StepStore, script string, initial json.RawMessage) string {
	t.Helper()
	loop := agentloop.New(agentloop.Config{
		LLM: newFakeLLM("fake",
			llm.CompletionResponse{Content: "```javascript\n" + script + "\n```", Model: "m"},
			llm.CompletionResponse{Content: "DONE\nok", Model: "m"},
		),
		Sessions:       sessions,
		Steps:          steps,
		SandboxBuilder: emptyBuilder{},
	})
	if _, err := loop.Run(context.Background(), agentloop.RunRequest{
		SessionID: "s1", Message: "go", InitialState: initial,
	}); err != nil {
		t.Fatalf("run: %v", err)
	}
	all := steps.All("s1")
	for i := len(all) - 1; i >= 0; i-- {
		if all[i].StepType == "execute_js_result" {
			return all[i].Content
		}
	}
	t.Fatal("no script result in the trace")
	return ""
}

// A session is an agent that lives across runs, so what it kept in state
// has to be there when its next run starts. The store already held the
// snapshot (SessionStore.UpdateData, read back as Session.Data); the
// loop started every run at {} regardless.
func TestRun_StateCarriesAcrossRuns(t *testing.T) {
	sessions := agentloopmem.NewSessionStore(nil)
	steps := agentloopmem.NewStepStore()

	runScripts(t, sessions, steps, "state.count = 1;", nil)
	got := runScripts(t, sessions, steps, "log('count=' + state.count);", nil)

	if !strings.Contains(got, "count=1") {
		t.Errorf("second run logged %q, want the state the first run kept (count=1)", got)
	}
}

// InitialState is what the host says is at hand now. It refreshes the
// keys it names and leaves the rest of what the agent kept alone.
func TestRun_InitialStateOverlaysTheCarriedState(t *testing.T) {
	sessions := agentloopmem.NewSessionStore(nil)
	steps := agentloopmem.NewStepStore()

	runScripts(t, sessions, steps, "state.kept = 'mine'; state.who = 'old';", nil)
	got := runScripts(t, sessions, steps, "log(state.kept + '/' + state.who);", json.RawMessage(`{"who":"new"}`))

	if !strings.Contains(got, "mine/new") {
		t.Errorf("second run logged %q, want mine/new: the host's key refreshed, the agent's key kept", got)
	}
}
