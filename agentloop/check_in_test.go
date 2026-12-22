package agentloop_test

import (
	"context"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/llm"
)

// The text is a user turn after the result, it stays in the history of the
// calls that follow, and a script that ends the run is not commented on.
func TestCheckIn_IsATurnOfItsOwnAndStays(t *testing.T) {
	r := toolRig(
		llm.CompletionResponse{ToolCalls: call("a", `{"code":"log(1)"}`)},
		llm.CompletionResponse{ToolCalls: call("b", `{"code":"log(2)"}`)},
		llm.CompletionResponse{ToolCalls: call("c", `{"code":"answer('done')"}`)},
	)
	var turns []int
	r.cfg.CheckIn = func(_ context.Context, in agentloop.CheckInInput) string {
		turns = append(turns, in.Turn)
		if in.Turn == 1 {
			return "Where do you stand?"
		}
		return ""
	}
	if res := r.run(t, "go"); res.FinalText != "done" {
		t.Fatalf("result = %+v", res)
	}
	if len(turns) != 2 || turns[0] != 1 || turns[1] != 2 {
		t.Errorf("asked at turns %v, want 1 and 2", turns)
	}
	var roles []string
	seen := 0
	for _, m := range r.last() {
		roles = append(roles, m.Role)
		if m.Role == "user" && m.Content == "Where do you stand?" {
			seen++
			if prev := roles[len(roles)-2]; prev != "tool" {
				t.Errorf("the check-in follows a %s message, want the result", prev)
			}
		}
	}
	if seen != 1 {
		t.Errorf("the check-in is in the last prompt %d times, want 1 (%v)", seen, roles)
	}
}
