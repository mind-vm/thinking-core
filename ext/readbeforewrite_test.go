package ext_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/ext"
	"github.com/mind-vm/thinking-core/sandbox"
)

// Under RequireReadBeforeWrite an edit of a file the run has not read is
// refused and told how to proceed. Reading it first, naming it in
// PreRead, or creating a new file all pass.
func TestRequireReadBeforeWrite(t *testing.T) {
	files := map[string]string{"a.go": "package x\n", "b.go": "package x\n"}

	sb, _ := workspaceAt(t, files, ext.WorkspaceOptions{RequireReadBeforeWrite: true, PreRead: []string{"b.go"}}, nil)

	if _, _, err := sb.ExecuteTurn(`editFile("a.go", "package x", "package y");`, nil); err == nil {
		t.Fatal("editing an unread file should be refused")
	} else if !strings.Contains(err.Error(), "readFile") {
		t.Errorf("refusal should name the way out, got %v", err)
	}

	if _, _, err := sb.ExecuteTurn(`readFile("a.go"); editFile("a.go", "package x", "package y");`, nil); err != nil {
		t.Errorf("reading first should allow the edit: %v", err)
	}
	if _, _, err := sb.ExecuteTurn(`editFile("b.go", "package x", "package y");`, nil); err != nil {
		t.Errorf("a preloaded file counts as read: %v", err)
	}
	if _, _, err := sb.ExecuteTurn(`writeFile("new.go", "package x\n");`, nil); err != nil {
		t.Errorf("a new file has nothing to read: %v", err)
	}
}

// A run knows what it wrote itself, so writing the file again is not a blind
// overwrite.
func TestRequireReadBeforeWriteKnowsItsOwnFiles(t *testing.T) {
	sb, _ := workspaceAt(t, nil, ext.WorkspaceOptions{RequireReadBeforeWrite: true}, nil)
	if _, _, err := sb.ExecuteTurn(`writeFile("n.go", "package a\n"); writeFile("n.go", "package b\n"); editFile("n.go", "package b", "package c");`, nil); err != nil {
		t.Errorf("rewriting its own file: %v", err)
	}
	sim, _ := simSandbox(t, nil, ext.WorkspaceOptions{RequireReadBeforeWrite: true})
	if _, _, err := sim.ExecuteTurn(`writeFile("n.go", "package a\n"); writeFile("n.go", "package b\n");`, nil); err != nil {
		t.Errorf("the same, simulated: %v", err)
	}
}

// After a wait the script runs again, perhaps in another process, and its
// readFile is answered from the cache. The call it had stopped at is not a
// replay, and has to find that the file was read.
func TestRequireReadBeforeWriteRemembersAReplayedRead(t *testing.T) {
	for _, first := range []string{`readFile("a.go")`, `readFiles(["b.go", "a.go:1-1"])`, `grep("package", {context: 2})`, `writeFile("new.go", "x")`} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte("package x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { root.Close() })
		cache := sandbox.NewMemoryCallCache()
		target := "a.go"
		if strings.HasPrefix(first, "writeFile") {
			target = "new.go"
		}
		script := first + `; sleep(5000); writeFile("` + target + `", "package y\n");`
		for i, resolutions := range []map[int]sandbox.Resolution{nil, {1: {Kind: "woke"}}} {
			sb := sandbox.New(ext.WorkspacePack(context.Background(), root, ext.WorkspaceOptions{RequireReadBeforeWrite: true}), sandbox.SleepPack())
			sb.SetSession(sandbox.Session{ID: "s", Seq: 1})
			sb.SetReplayCache(cache)
			sb.SetResolutions(resolutions)
			_, _, err := sb.ExecuteTurn(script, nil)
			if i == 0 && !errors.As(err, new(*sandbox.Suspension)) {
				t.Fatalf("%s: first run: %v, want it to stop at sleep()", first, err)
			}
			if i == 1 && err != nil {
				t.Errorf("%s: after the wait: %v", first, err)
			}
		}
	}
}
