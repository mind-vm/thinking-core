package agent

import (
	"fmt"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/codeit/config"
)

// The reason to keep notes and the function come together: the function alone
// is not used, and the text alone names a function that throws.
func TestTheModelKeepsNotesAndSeesThemAgain(t *testing.T) {
	r := newRig(t, ModeAsk, false, `note("looking for x"); log("found")`, `note(""); log("not reached")`, `answer("done")`)
	r.SetModel(config.Resolved{ID: "m", Client: r.model, Model: config.Model{Channel: "tool"}})
	r.say(t, "go")
	system := r.model.reqs[0].Messages[0].Content
	for _, want := range []string{fmt.Sprintf(takesNotes, "JavaScript"), "declare function note(text: string): void;"} {
		if !strings.Contains(system, want) {
			t.Errorf("the prompt lacks %q", want)
		}
	}
	all := func(i int) (s string) {
		for _, m := range r.model.reqs[i].Messages[1:] {
			s += m.Content + "\n"
			for _, c := range m.ToolCalls {
				s += c.Arguments + "\n"
			}
		}
		return s
	}
	if got := all(2); !strings.Contains(got, "looking for x") || !strings.Contains(got, "found") {
		t.Errorf("the note is not in the later turns:\n%s", got)
	}
	if got := all(2); !strings.Contains(got, "note: text is required") {
		t.Errorf("an empty note passed:\n%s", got)
	}
}

// The text channel drops the bodies of earlier scripts, and notes with them.
func TestNoNotesWhereTheyWouldBeLost(t *testing.T) {
	r := newRig(t, ModeAsk, false, `answer("done")`)
	r.say(t, "go")
	if system := r.model.reqs[0].Messages[0].Content; strings.Contains(system, "note(") {
		t.Error("the text channel is told to keep notes")
	}
}
