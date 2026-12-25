package agent

import (
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/codeit/config"
)

func TestTheCheckInComesAfterFifteenScriptsThatOnlyLook(t *testing.T) {
	var s lookStreak
	ask := func(n int) (at []int) {
		for i := 1; i <= n; i++ {
			if s.next() != "" {
				at = append(at, i)
			}
		}
		return at
	}
	if at := ask(31); len(at) != 2 || at[0] != 15 || at[1] != 30 {
		t.Fatalf("asked at %v, want 15 and 30", at)
	}
	// A script that acts starts the count again.
	s.act()
	if at := ask(15); at != nil {
		t.Errorf("asked at %v although the first of these scripts acted", at)
	}
	if at := ask(1); len(at) != 1 {
		t.Error("not asked after fifteen more that only looked")
	}
}

func TestAScriptThatOnlyNotesIsToldWhatComesNext(t *testing.T) {
	for language, scripts := range map[string][]string{
		JavaScript: {`note("done, answer now")`, `note("a"); log("out")`, `note("b"); readFile("a.txt")`, `const x = 1`, `note("c"); nope()`, `note("again")`, `answer("x")`},
		Python:     {`note("done, answer now")`, `note("a"); print("out")`, `note("b"); t = read_file("a.txt")`, `x = 1`, "note('c')\n1 / 0", `note("again")`, `answer("x")`},
	} {
		r := newRigIn(t, language, ModeAuto, true, scripts...)
		r.SetModel(config.Resolved{ID: "m", Client: r.model, Model: config.Model{Channel: "tool"}})
		if done, _ := r.say(t, "go"); done.Err != nil || done.Result.FinalText != "x" {
			t.Fatalf("%s: %+v", language, done)
		}
		var told []int
		for i, m := range r.model.reqs[len(scripts)-1].Messages {
			if strings.HasPrefix(m.Content, "Your note is kept") {
				told = append(told, i)
			}
		}
		// The first script and the last: every other one brought something
		// back, did something, or took no note.
		if len(told) != 2 {
			t.Errorf("%s: told %d times, want 2", language, len(told))
		}
		if last := r.model.reqs[1].Messages; !strings.Contains(last[len(last)-1].Content+last[len(last)-2].Content, "call answer(result)") {
			t.Errorf("%s: not told right after the first script", language)
		}
	}
}
