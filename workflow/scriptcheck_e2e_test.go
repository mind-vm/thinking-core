package workflow

import (
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

// The engine must wire the check into every phase: a script that reaches for
// eval is refused with a result the model reads, and nothing it wrote before
// the eval runs, so `state` is as it was.
func TestScriptCheck_RejectsEvalBeforeItRuns(t *testing.T) {
	r := newRig(t, nil,
		fakellm.Script(`state.touched = true;
eval("state.evaled = true");`),
		fakellm.Script(`answer(JSON.stringify({touched: state.touched, evaled: state.evaled}))`),
	)
	r.define("a", nil, Limits{})
	ag := r.start("a", "go")
	r.run()
	r.waitStatus(ag.ID, StatusCompleted, wait)

	var refused, final string
	for _, s := range r.steps(ag.ID) {
		if s.StepType == "execute_js_result" && strings.Contains(s.Content, "script check:") {
			refused = s.Content
		}
		if s.StepType == "response" {
			final = s.Content
		}
	}
	if !strings.Contains(refused, "eval is not available") {
		t.Fatalf("no refused-script result naming eval; steps: %v", r.stepTypes(ag.ID))
	}
	if strings.Contains(final, "true") {
		t.Fatalf("the refused script ran: %q", final)
	}
	reqs := r.llm.Requests()
	if len(reqs) != 2 {
		t.Fatalf("model requests = %d, want 2", len(reqs))
	}
	if !strings.Contains(string(reqs[1]), "script check:") {
		t.Fatal("the second Think did not see the refusal")
	}
}
