package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUndoTakesBackOneRunAtATime(t *testing.T) {
	r := newRig(t, ModeAuto, false,
		edit+`writeFile("new.sh", "x"); exec(["true"]); answer("1")`,
		`log(readFile("a.txt"))`, `answer("only looked")`,
		`readFile("a.txt"); editFile("a.txt", "two", "three"); exec(["true"]); answer("3")`,
		`answer("4")`)
	if err := os.Chmod(filepath.Join(r.root, "a.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	undo := func(want string) {
		t.Helper()
		got, err := r.Undo()
		if err != nil || strings.Join(got, " ") != want {
			t.Fatalf("undo = %q, %v; want %q", got, err, want)
		}
	}
	r.say(t, "one")
	r.say(t, "two")
	r.say(t, "three")
	undo("a.txt")
	if r.file(t) != "two\n" {
		t.Errorf("after one undo: %q", r.file(t))
	}
	undo("a.txt new.sh")
	if _, err := os.Stat(filepath.Join(r.root, "new.sh")); !errors.Is(err, os.ErrNotExist) || r.file(t) != "one\n" {
		t.Errorf("after two: %q, new.sh %v", r.file(t), err)
	}
	if info, _ := os.Stat(filepath.Join(r.root, "a.txt")); info.Mode().Perm() != 0o755 {
		t.Errorf("mode = %v", info.Mode())
	}
	if _, err := r.Undo(); !errors.Is(err, ErrNothingToUndo) {
		t.Errorf("a third: %v", err)
	}
	// The model is told, once.
	r.say(t, "go on")
	reqs := r.model.reqs
	msgs := reqs[len(reqs)-1].Messages
	if got := msgs[len(msgs)-1].Content; !strings.HasPrefix(got, "(I undid your last changes to a.txt, new.sh.") || !strings.HasSuffix(got, "go on") {
		t.Errorf("the model read %q", got)
	}
}

// A file someone edited after the run holds their work.
func TestUndoTouchesNothingThatChangedSince(t *testing.T) {
	r := newRig(t, ModeAuto, false, edit+`writeFile("b.txt", "b"); exec(["true"]); answer("1")`)
	r.say(t, "go")
	if err := os.WriteFile(filepath.Join(r.root, "b.txt"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := r.Undo(); err == nil || !strings.Contains(err.Error(), "b.txt (changed since)") {
		t.Errorf("undo = %q, %v", got, err)
	}
	if r.file(t) != "two\n" {
		t.Error("the other file was taken back")
	}
}
