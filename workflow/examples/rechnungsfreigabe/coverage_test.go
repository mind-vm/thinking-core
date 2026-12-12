package rechnungsfreigabe_test

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/cmd/workflow/cli"
	"github.com/mind-vm/thinking-core/workflow/examples/rechnungsfreigabe/host"
	"github.com/mind-vm/thinking-core/workflow/flowstate"
)

var update = flag.Bool("update", false, "rewrite the golden coverage")

// coverageOf simulates the scenarios in dir and returns what they cover.
func coverageOf(t *testing.T, dir string) (flowstate.State, []byte) {
	t.Helper()
	caps, effects := host.New(host.Backend{})
	out := filepath.Join(t.TempDir(), "coverage.json")
	var stdout, stderr bytes.Buffer
	if c := cli.Run(context.Background(), []string{"simulate", "--definitions", ".", "--scenario", dir, "--coverage", out},
		&stdout, &stderr, cli.Options{Capabilities: caps, Effects: effects}); c != 0 {
		t.Fatalf("simulate exited %d:\n%s", c, stderr.String())
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var st flowstate.State
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	return st, raw
}

// The eight shipped scenarios cover every node of the diagram; the golden file
// holds the exact badges, which were read against workflow.js by eye (for
// instance: the approval is reached by the three scenarios over the limit, the
// reminder effect by the one that stays unpaid).
func TestCoverageOfTheShippedScenarios(t *testing.T) {
	st, raw := coverageOf(t, "scenarios")
	for id, n := range st.Nodes {
		if n.Status != "done" {
			t.Errorf("node %s is %q: no shipped scenario reaches it", id, n.Status)
		}
	}
	golden := filepath.Join("testdata", "coverage.golden.json")
	if *update {
		if err := os.WriteFile(golden, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, want) {
		t.Errorf("coverage moved; rerun with -update and read the diff:\n%s", raw)
	}
}

// Without the one scenario that leaves the invoice unpaid, the reminder is
// covered by nothing and shows as skipped, not as idle.
func TestCoverageShowsWhatNoScenarioReaches(t *testing.T) {
	dir := t.TempDir()
	ents, err := os.ReadDir("scenarios")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if e.Name() == "nicht_bezahlt_erinnerung.yaml" {
			continue
		}
		b, err := os.ReadFile(filepath.Join("scenarios", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, e.Name()), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, _ := coverageOf(t, dir)
	if got := st.Nodes["zahlung/effect:notify"]; got.Status != "skipped" || got.Badge != "" {
		t.Errorf("the reminder = %+v, want skipped without a badge", got)
	}
	if got := st.Nodes["versand/effect:notify"]; got.Status != "done" {
		t.Errorf("the mail = %+v, want done", got)
	}
}
