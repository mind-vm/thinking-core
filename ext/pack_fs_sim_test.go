package ext_test

import (
	"context"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/ext"
	"github.com/mind-vm/thinking-core/sandbox"
)

var simTree = map[string]string{
	"a.go":          "package x\n\nfunc A() {}\nfunc B() {}\n",
	"d/b.txt":       "one\ntwo\nTHREE\n",
	"d/sub/c.go":    "package c\nfunc C() {}\n",
	"dup.txt":       "x x x\n",
	"README.md":     "# Title\nhello\n",
	".git/config":   "[core]\n",
	"d/bin.dat":     "a\x00b",
	"big.txt":       strings.Repeat("line of text\n", 200),
	"unicode/ü.txt": "größe\n",
}

// simSandbox builds a workspace sandbox whose world is the SimState only: the
// root is an empty directory, so anything that reached the host would find
// nothing and the parity would fail.
func simSandbox(t *testing.T, files map[string]string, opts ext.WorkspaceOptions) (*sandbox.Sandbox, *sandbox.SimState) {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	st, err := sandbox.NewSimState(nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if err := st.Put("workspace/"+name, content); err != nil {
			t.Fatal(err)
		}
	}
	sb := sandbox.New(ext.WorkspacePack(context.Background(), root, opts))
	sb.SetPolicy(sandbox.AllowAll)
	sb.SetGate(sandbox.GateConfig{Simulation: &sandbox.Simulation{State: st}})
	return sb, st
}

// outcome runs one expression and returns what the next turn would see: the
// JSON result, or the error message the script catches.
func outcome(t *testing.T, sb *sandbox.Sandbox, expr string) string {
	t.Helper()
	script := "try { state.v = " + expr + "; } catch (e) { state.e = String(e.message); }"
	_, ret, err := sb.ExecuteTurn(script, json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("%s: execute: %v", expr, err)
	}
	// Re-marshalled through any: map key order is not the pack's to promise.
	var v any
	if err := json.Unmarshal(ret, &v); err != nil {
		t.Fatal(err)
	}
	canon, _ := json.Marshal(v)
	return string(canon)
}

var (
	osOp      = regexp.MustCompile(`\b(statat|openat|open|stat) `)
	listEntry = regexp.MustCompile(`\{[^{}]*"dir":true[^{}]*\}`)
	sizeField = regexp.MustCompile(`"size":\d+`)
)

// normalise removes the two things that are the OS's, not the pack's: a
// directory's own size, and the syscall name in a path error.
func normalise(s string) string {
	s = listEntry.ReplaceAllStringFunc(s, func(e string) string { return sizeField.ReplaceAllString(e, `"size":0`) })
	return osOp.ReplaceAllString(s, "")
}

// The simulated workspace is the real pack's code on a different tree, so its
// answers and its error texts must be the real pack's. Each step runs on a
// real temp directory and on a SimState seeded with the same files, in order,
// so a write is read back in both.
func TestWorkspaceSimulationParity(t *testing.T) {
	opts := ext.WorkspaceOptions{MaxFileBytes: 1000, MaxResults: 5}
	real, _ := workspaceAt(t, simTree, opts, sandbox.AllowAll)
	sim, _ := simSandbox(t, simTree, opts)

	steps := []string{
		`readFile("a.go")`,
		`readFile("a.go", {offset: 3, limit: 1})`,
		`readFile("big.txt")`,
		`readFile("unicode/ü.txt")`,
		`readFile("missing.txt")`,
		`readFile("d")`,
		`readFile("a.go/x")`,
		`readFile("../x")`,
		`readFile("/etc/passwd")`,
		`readFiles(["a.go", "a.go:2-3", "a.go:3", "unicode/ü.txt"])`,
		`readFiles(["a.go", "missing.txt", "../x", "d", "a.go:3-2"])`,
		`readFiles(["missing.txt", "d"])`,
		`readFiles([])`,
		`readFiles("a.go")`,
		`listDir()`,
		`listDir(".")`,
		`listDir("d")`,
		`listDir("missing")`,
		`glob("**/*.go")`,
		`glob("d/*")`,
		`glob("**")`,
		`glob("")`,
		`glob("[")`,
		`glob("nothing/**")`,
		`grep("func")`,
		`grep("two", {ignoreCase: true})`,
		`grep("func \\w", {glob: "**/*.go", limit: 2})`,
		`grep("func", {context: 1})`,
		`grep("two|three", {context: 2, glob: "**/*.go"})`,
		`grep("x", {glob: "nothing/*.zzz"})`,
		`grep("(")`,
		`grep("")`,
		`editFile("dup.txt", "x", "y")`,
		`editFile("dup.txt", "q", "y")`,
		`editFile("dup.txt", "", "y")`,
		`editFile("missing.txt", "a", "b")`,
		`editFile("dup.txt", "x", "y", {all: true})`,
		`readFile("dup.txt")`,
		`editFile("a.go", "func A", "func Z")`,
		`readFile("a.go")`,
		`writeFile("new/deep/f.txt", "fresh\n")`,
		`readFile("new/deep/f.txt")`,
		`writeFile("d", "x")`,
		`writeFile("/abs", "x")`,
		`writeFile("a.go", "package y\n")`,
		`listDir("new")`,
		`glob("**/*.txt")`,
		`grep("fresh")`,
	}
	for _, expr := range steps {
		r, s := normalise(outcome(t, real, expr)), normalise(outcome(t, sim, expr))
		if r != s {
			t.Errorf("%s\n real: %s\n  sim: %s", expr, r, s)
		}
	}
}

// Validate runs for real in a simulation. It must read the virtual file, never
// the root: here the root is empty and the file exists only in the SimState.
func TestWorkspaceSimulationValidateNeverTouchesRoot(t *testing.T) {
	sb, st := simSandbox(t, map[string]string{"only.txt": "alpha beta\n"}, ext.WorkspaceOptions{RequireReadBeforeWrite: true})

	// Unread: the refusal comes from the virtual file existing, which the
	// empty root would call "new" and let through.
	if _, _, err := sb.ExecuteTurn(`editFile("only.txt", "alpha", "gamma")`, nil); err == nil || !strings.Contains(err.Error(), "has not been read") {
		t.Fatalf("an unread virtual file must be refused, got %v", err)
	}
	if _, _, err := sb.ExecuteTurn(`writeFile("only.txt", "x")`, nil); err == nil || !strings.Contains(err.Error(), "has not been read") {
		t.Fatalf("an unread virtual file must not be overwritten, got %v", err)
	}
	if _, _, err := sb.ExecuteTurn(`readFile("only.txt"); editFile("only.txt", "alpha", "gamma")`, nil); err != nil {
		t.Fatalf("read then edit: %v", err)
	}
	if v, _ := st.Get("workspace/only.txt"); v != "gamma beta\n" {
		t.Errorf("virtual file = %q", v)
	}
	if v, _ := st.Get("workspace.read/only.txt"); v != true {
		t.Errorf("the read is not recorded in the world: %v", v)
	}
	// A match count from the virtual text: the root has no such file.
	_, _, err := sb.ExecuteTurn(`editFile("only.txt", "nope", "x")`, nil)
	if err == nil || !strings.Contains(err.Error(), "does not contain that text") {
		t.Errorf("edit validation must count in the virtual file, got %v", err)
	}
	// A directory in the virtual tree is refused as one.
	if _, _, err := sb.ExecuteTurn(`writeFile("d/e.txt", "x"); writeFile("d", "y")`, nil); err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Errorf("a virtual directory must refuse writeFile, got %v", err)
	}
}

// Nothing of the host moves: the real directory stays empty however the
// script writes.
func TestWorkspaceSimulationLeavesHostUntouched(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	st, _ := sandbox.NewSimState(nil)
	sb := sandbox.New(ext.WorkspacePack(context.Background(), root, ext.WorkspaceOptions{
		BeforeWrite: func(context.Context, string) { t.Error("BeforeWrite reads the host and must not run in a simulation") },
	}))
	sb.SetPolicy(sandbox.AllowAll)
	sb.SetGate(sandbox.GateConfig{Simulation: &sandbox.Simulation{State: st}})
	if _, _, err := sb.ExecuteTurn(`writeFile("a/b.txt", "x"); editFile("a/b.txt", "x", "y");`, nil); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("the host directory was touched: %v", entries)
	}
	if v, _ := st.Get("workspace/a/b.txt"); v != "y" {
		t.Errorf("virtual file = %v", v)
	}
}
