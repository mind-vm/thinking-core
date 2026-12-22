package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestChangesCompareWithTheFirstState(t *testing.T) {
	r := newRig(t, ModeAuto, false,
		edit+`writeFile("new.txt", "n\n"); writeFile("tmp.txt", "x"); exec(["rm", "tmp.txt"]); answer("a")`,
		`readFile("a.txt"); editFile("a.txt", "two", "three"); exec(["true"]); answer("b")`,
		`readFile("a.txt"); editFile("a.txt", "three", "one"); exec(["true"]); answer("c")`)
	summary := func() string {
		var out []string
		for _, p := range r.Changes() {
			out = append(out, p.Path+": "+strings.ReplaceAll(body(p), "\n", " "))
		}
		return strings.Join(out, "| ")
	}
	r.say(t, "1")
	r.say(t, "2")
	if got, want := summary(), "a.txt: -one +three | new.txt: +n "; got != want {
		t.Errorf("changes = %q, want %q", got, want)
	}
	r.say(t, "3")
	if got, want := summary(), "new.txt: +n "; got != want {
		t.Errorf("an edit taken back: %q, want %q", got, want)
	}
}

func TestFilesFollowsGitignore(t *testing.T) {
	r := newRig(t, ModeAsk, false)
	put := func(name, s string) {
		p := filepath.Join(r.root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("src/ä b.go", "x")
	put("out/x.bin", "x")
	put(".gitignore", "out/\n")
	put(".cache/y", "x")
	list := func() string {
		l, err := r.Files(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(l, "|")
	}
	if got := list(); got != ".gitignore|a.txt|out/x.bin|src/ä b.go" {
		t.Errorf("without git: %q", got)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "a.txt"}} {
		if out, err := exec.Command("git", append([]string{"-C", r.root}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("git: %v %s", err, out)
		}
	}
	if err := os.Remove(filepath.Join(r.root, "a.txt")); err != nil {
		t.Fatal(err)
	}
	if got := list(); got != ".cache/y|.gitignore|src/ä b.go" {
		t.Errorf("with git: %q", got)
	}
}

func TestReadFileStaysInside(t *testing.T) {
	r := newRig(t, ModeAsk, false)
	if err := os.Symlink("/etc/hosts", filepath.Join(r.root, "link")); err != nil {
		t.Skip(err)
	}
	for _, p := range []string{"link", "../x", "/etc/hosts", "."} {
		if s, err := r.ReadFile(p); err == nil {
			t.Errorf("%s was read: %q", p, s)
		}
	}
	if s, err := r.ReadFile("a.txt"); err != nil || s != "one\n" {
		t.Errorf("a.txt = %q, %v", s, err)
	}
}
