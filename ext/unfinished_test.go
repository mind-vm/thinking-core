package ext_test

import (
	"testing"

	"github.com/mind-vm/thinking-core/ext"
)

func TestUnfinishedHint(t *testing.T) {
	for text, want := range map[string]bool{
		// Verbatim end of a run of glm-5.3-flash that had changed nothing.
		"Both bugs reproduce. Now let me design the fix:\n\n**Bug 1:** writeFile should record the path.\n\nAlso `validateWrite` comment update.\n\nLet's implement.": true,
		"The cause is clear. Now I'll add the test.":     true,
		"Next, let me run the tests":                     true,
		"Here is the plan:":                              true,
		"- Okay, I need to look at step.go first.":       true,
		"Fixed. All tests pass.":                         false,
		"I fixed it. Let me know if you want more.":      false,
		"First I'll note the cause. It was the context.": false,
		"Use `let me` in the prompt.":                    false,
		"Version 1.2 will let us do it.":                 false,
		"":                                               false,
	} {
		if got := ext.UnfinishedHint(text) != ""; got != want {
			t.Errorf("%q: unfinished = %v, want %v", text, got, want)
		}
	}
}
