package agentloop_test

import (
	"strings"
	"testing"
)

// A model that reassigns state gets the fix back in the next message and
// loses nothing; a Map put in state is reported by path in the result of
// the turn that did it, with the turn's own logs intact.
func TestRun_StateReplacementAndUnsavableValuesReachTheModel(t *testing.T) {
	res, fake := runScripted(t,
		script(`state = {a: 1};`),
		script(`state.a = 1; state.byCustomer = new Map([["x", 1]]); log("saved");`),
		script(`answer("done")`),
	)
	calls := fake.Calls()
	if len(calls) < 3 {
		t.Fatalf("got %d LLM calls, want 3 (%+v)", len(calls), res)
	}
	var first string
	for _, m := range calls[1].Messages {
		first += m.Content + "\n"
	}
	if got := first; !strings.Contains(got, "state cannot be replaced") || !strings.Contains(got, "state.rows = rows") {
		t.Errorf("turn 1 error did not name the fix:\n%s", got)
	}
	var got string
	for _, m := range calls[2].Messages {
		got += m.Content + "\n"
	}
	if !strings.Contains(got, "NOTICE: state.byCustomer is a Map; it was saved as {}") || !strings.Contains(got, "saved") {
		t.Errorf("turn 2 result lacks the Map notice or its logs:\n%s", got)
	}
}
