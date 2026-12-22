package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/codeit/agent"
	"github.com/mind-vm/thinking-core/codeit/diff"
)

func TestShowPreview(t *testing.T) {
	file := func(old, new string) agent.Preview {
		p := agent.Preview{Path: "a.go", Hunks: diff.Texts(old, new, 3)}
		p.Added, p.Removed = diff.Count(p.Hunks)
		return p
	}
	for _, tc := range []struct {
		name string
		p    agent.Preview
		want string
	}{
		{"an edit", file("a\nb\n", "a\nc\n"), "  a.go  +1 −1\n  @@ -1,2 +1,2 @@\n   a\n  -b\n  +c\n"},
		// A cursor movement in the change would hide the line above it.
		{"an escape sequence", file("", "evil()\x1b[1A\x1b[2K\u202e\n"), "  a.go  +1 −0\n  @@ -0,0 +1,1 @@\n  +evil()␛[1A␛[2K\uFFFD\n"},
		{"a command", agent.Preview{Argv: []string{"git", "commit", "-m", "a b", ""}, Cwd: "sub", Env: []string{"A=1"}, Input: "x\ny"},
			"  $ git commit -m \"a b\" \"\"\n    in sub\n    with A=1\n    stdin:\n    x\n    y\n"},
		{"a request", agent.Preview{Method: "POST", URL: "https://x.example", Body: "b"}, "  POST https://x.example\n  b\n"},
		{"a note", agent.Preview{Path: "bin", Note: "not a text file"}, "  bin  +0 −0\n  (not a text file)\n"},
	} {
		if got := showPreview(tc.p); got != tc.want {
			t.Errorf("%s:\n%q\nwant:\n%q", tc.name, got, tc.want)
		}
	}
}

func TestALongPreviewSaysWhatItLeavesOut(t *testing.T) {
	var s strings.Builder
	for i := range 100 {
		fmt.Fprintf(&s, "%d\n", i)
	}
	got := showPreview(agent.Preview{Path: "a", Hunks: diff.Texts("", s.String(), 3)})
	if !strings.Contains(got, "+79\n") || strings.Contains(got, "+80\n") || !strings.Contains(got, "20 more lines are not shown") {
		t.Errorf("preview:\n%s", got)
	}
}

func TestParseGit(t *testing.T) {
	for in, want := range map[string]string{
		"## main...origin/main [ahead 1]\n":     "main",
		"## feat/x\n M a\n?? b\n":               "feat/x +2",
		"## HEAD (no branch)\n":                 "detached",
		"## No commits yet on main\n?? a.txt\n": "main +1",
	} {
		if got := parseGit(in); got != want {
			t.Errorf("%q = %q, want %q", in, got, want)
		}
	}
}

func TestOnlyWebAddressesAreOpened(t *testing.T) {
	for _, a := range []string{"file:///etc/passwd", "vscode://x", "https:", "-a Calculator", "javascript:alert(1)"} {
		if openBrowser(a) == nil {
			t.Errorf("%q was handed to the system", a)
		}
	}
}
