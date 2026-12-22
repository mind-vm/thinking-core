package ext_test

import (
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/ext"
	"github.com/mind-vm/thinking-core/sandbox"
)

func TestGrepContext(t *testing.T) {
	sb, _ := workspaceAt(t, map[string]string{"a.go": "1\nX2\n3\n4\n5\n6\nX7\n8\nX9\n"}, ext.WorkspaceOptions{}, nil)
	for script, want := range map[string]string{
		// 7 and 9 share line 8, 2 stands alone.
		`return grep("X", {context: 1})`:           `[{"from":1,"line":2,"path":"a.go","text":"1\nX2\n3"},{"from":6,"line":7,"path":"a.go","text":"6\nX7\n8\nX9\n"}]`,
		`return grep("X", {context: 1, limit: 2})`: `[{"from":1,"line":2,"path":"a.go","text":"1\nX2\n3"},{"from":6,"line":7,"path":"a.go","text":"6\nX7\n8"}]`,
		// Line 4 touches 5: one entry, or the reader could not tell.
		`return grep("X2|6", {context: 2}).length`:   `1`,
		`return grep("X2")`:                          `[{"line":2,"path":"a.go","text":"X2"}]`,
		`return grep("X2", {context: -3})`:           `[{"line":2,"path":"a.go","text":"X2"}]`,
		`return grep("X2", {context: 9999})[0].from`: `1`,
	} {
		if got := run(t, sb, script); got != want {
			t.Errorf("%s\n got %s\nwant %s", script, got, want)
		}
	}
}

func TestGrepContextCountsAsReading(t *testing.T) {
	sb, _ := workspaceAt(t, map[string]string{"a.go": "a\n", "b.go": "b\n"}, ext.WorkspaceOptions{RequireReadBeforeWrite: true}, sandbox.AllowAll)
	run(t, sb, `grep("a", {context: 3}); grep("b"); editFile("a.go", "a", "A"); return 1`)
	// The bare line of a match is no look at the file.
	if msg := runErr(t, sb, `editFile("b.go", "b", "B")`); !strings.Contains(msg, "has not been read") {
		t.Errorf("got %q", msg)
	}
}
