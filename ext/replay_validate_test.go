package ext_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/mind-vm/thinking-core/ext"
	"github.com/mind-vm/thinking-core/sandbox"
)

// A suspended script runs again from the top, often in another process, and
// the edits before the wait replay from the cache. Their Validate must not
// refuse them for what their own first run did: the edited text is gone, and
// the readFile that satisfied RequireReadBeforeWrite was answered from the
// cache, so this process never saw it. The CLI met this as two editFile calls
// in one script, the second one's approval suspending the run.
func TestReplayedEditsAreNotRefused(t *testing.T) {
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
	script := `readFile("a.go"); editFile("a.go", "package x", "package y"); writeFile("a.go", "package z\n"); sleep(5000)`
	for i := 0; i < 2; i++ {
		// A fresh sandbox each time: the re-run is a new process.
		sb := sandbox.New(ext.WorkspacePack(context.Background(), root, ext.WorkspaceOptions{RequireReadBeforeWrite: true}), sandbox.SleepPack())
		sb.SetSession(sandbox.Session{ID: "sess", Seq: 1})
		sb.SetReplayCache(cache)
		if _, _, err := sb.ExecuteTurn(script, nil); !errors.As(err, new(*sandbox.Suspension)) {
			t.Fatalf("run %d: %v, want the script to reach sleep() again", i+1, err)
		}
	}
	got, _ := os.ReadFile(filepath.Join(dir, "a.go"))
	if string(got) != "package z\n" {
		t.Errorf("a.go = %q, want %q", got, "package z\n")
	}
}
