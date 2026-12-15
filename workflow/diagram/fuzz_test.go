package diagram

import (
	"testing"

	"github.com/mind-vm/thinking-core/workflow/scriptcheck"
)

// FuzzGenerate holds the generator to its contract on arbitrary scripts: if
// the code check accepts a script, Generate must produce a graph that is
// consistent with itself, and must not panic (Generate recovers, so a panic
// shows as an error and fails here).
func FuzzGenerate(f *testing.F) {
	for _, code := range nonASCIISeeds {
		f.Add(code)
	}
	for _, code := range seedScripts(f) {
		f.Add(code)
	}
	for _, code := range signalScripts {
		f.Add(code)
	}
	agents := map[string]bool{"klassifizieren": true, "anschreiben": true}
	f.Fuzz(func(t *testing.T, code string) {
		if scriptcheck.CheckWorkflow(code, agents) != nil {
			return
		}
		g, err := Generate(code, opts)
		if err != nil {
			t.Fatalf("accepted by the check, refused by Generate: %v", err)
		}
		if bad := invariants(g); len(bad) > 0 {
			t.Fatalf("invariants broken: %v", bad)
		}
		if validate(t, diagramJSON(t, g)) != nil {
			t.Fatal("not valid FlowJSON")
		}
		_ = g.Mermaid()
	})
}

func seedScripts(tb testing.TB) []string {
	var out []string
	for _, c := range corpus(tb) {
		out = append(out, c)
	}
	return out
}
