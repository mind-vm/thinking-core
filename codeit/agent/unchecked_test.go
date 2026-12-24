package agent

import "testing"

// The model is asked once and may answer all the same; the person is told then.
func TestDoneNamesWhatNoCommandHasSeen(t *testing.T) {
	r := newRig(t, ModeAuto, false,
		`exec(["true"]); writeFile("new.go", ["package x"]); answer("1")`, `answer("still 1")`,
		`answer("only a question")`,
		`writeFile("other.go", ["package y"]); exec(["true"]); answer("3")`)
	for _, want := range []string{"not checked: no command ran after the last change to new.go", "", ""} {
		done, _ := r.say(t, "go")
		if done.Err != nil {
			t.Fatal(done.Err)
		}
		if got := done.UncheckedNote(); got != want {
			t.Errorf("after %q: note %q, want %q", done.Result.FinalText, got, want)
		}
	}
}

func TestUncheckedNoteIsOneSafeLine(t *testing.T) {
	got := Done{Unchecked: []string{"a", "b\x1b[2K\n", "c", "d", "e"}}.UncheckedNote()
	if want := "not checked: no command ran after the last change to a, b␛[2K␊, c and 2 more"; got != want {
		t.Errorf("note = %q, want %q", got, want)
	}
}
