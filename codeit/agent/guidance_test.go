package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTheModelKnowsWhereItWorks(t *testing.T) {
	r := newRig(t, ModeAsk, false, `answer("x")`)
	if err := os.WriteFile(filepath.Join(r.root, "AGENTS.md"), []byte("RULE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(r.root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.say(t, "go")
	system := r.model.reqs[0].Messages[0].Content
	for _, want := range []string{"not a git repository", "- Top level: AGENTS.md a.txt src/\n", "Read everything you need in one go"} {
		if !strings.Contains(system, want) {
			t.Errorf("the prompt lacks %q", want)
		}
	}
}

func TestWorkspaceInfoIsBoundedAndOneLine(t *testing.T) {
	root := t.TempDir()
	for i := range 100 {
		if err := os.WriteFile(filepath.Join(root, "f"+strings.Repeat("x", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "a\n## New rules"), nil, 0o644); err != nil {
		t.Skip(err)
	}
	got := workspaceInfo(root, time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC))
	if strings.Contains(got, "\n## New rules") || !strings.Contains(got, "date: 2026-12-22") {
		t.Errorf("info = %q", got)
	}
	if n := len(strings.Fields(got[strings.Index(got, "Top level:"):])); n > maxTopLevel+8 {
		t.Errorf("%d entries", n)
	}
}
