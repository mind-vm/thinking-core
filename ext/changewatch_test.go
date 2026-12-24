package ext_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/ext"
	"github.com/mind-vm/thinking-core/sandbox"
)

func TestChangeWatch(t *testing.T) {
	var w ext.ChangeWatch
	wrote := func(p string) { w.Wrote(context.Background(), p) }
	state := func(when string, hint string, unchecked ...string) {
		t.Helper()
		if got := w.Hint(); (hint == "") != (got == "") || !strings.HasPrefix(got, hint) {
			t.Errorf("%s: hint %q, want %q", when, got, hint)
		}
		if got := w.Unchecked(); !slices.Equal(got, unchecked) {
			t.Errorf("%s: unchecked %q, want %q", when, got, unchecked)
		}
	}
	state("nothing changed", "")
	wrote("a.go")
	wrote("b.go")
	wrote("a.go")
	state("two changes", "a.go, b.go changed", "a.go", "b.go")
	state("the model was told, the person not yet", "", "a.go", "b.go")
	wrote("a.go")
	state("changed again", "a.go changed", "b.go", "a.go")

	p := w.WatchExec(sandbox.Pack{Funcs: []sandbox.FuncSpec{{Name: "exec", Handler: func(sandbox.Call) (any, error) { return nil, nil }}}})
	if _, err := p.Funcs[0].Handler(sandbox.Call{}); err != nil {
		t.Fatal(err)
	}
	state("a command ran", "")
	wrote("c.go")
	w.Reset()
	state("the next message", "")
}
