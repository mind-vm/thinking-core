// Package rechnungsfreigabe_test keeps the lead example green: every scenario
// it ships runs through the simulator on every `go test`, with the same host
// functions the example binary registers. The engine half of the promise (the
// same scenarios held against a real worker and database) is
// TestRechnungsfreigabeE2E in cmd/workflow.
package rechnungsfreigabe_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/cmd/workflow/cli"
	"github.com/mind-vm/thinking-core/workflow/examples/rechnungsfreigabe/host"
)

// shipped is every scenario the README names, so deleting one is a deliberate
// act and not something the directory listing hides.
var shipped = []string{
	"anschreiben_scheitert", "email_nur_aus_agent", "freigabe_laeuft_ab", "genau_10000",
	"nicht_bezahlt_erinnerung", "ueber_limit_abgelehnt", "ueber_limit_freigegeben", "unter_limit",
}

func TestEveryScenarioPasses(t *testing.T) {
	caps, effects := host.New(host.Backend{})
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), []string{"simulate", "--definitions", ".", "--scenario", "scenarios"},
		&stdout, &stderr, cli.Options{Capabilities: caps, Effects: effects})
	if code != 0 {
		t.Fatalf("simulate exited %d:\n%s", code, stderr.String())
	}
	var reports []struct {
		Scenario string
		Runs     []struct {
			Status  string
			Effects []struct{ Name string }
			Expect  *struct{ Passed bool }
		}
	}
	if err := json.Unmarshal(stdout.Bytes(), &reports); err != nil {
		t.Fatal(err)
	}
	seen := map[string][]string{}
	for _, r := range reports {
		if len(r.Runs) != 1 || r.Runs[0].Expect == nil || !r.Runs[0].Expect.Passed {
			t.Errorf("%s: %+v", r.Scenario, r.Runs)
		}
		for _, e := range r.Runs[0].Effects {
			seen[r.Scenario] = append(seen[r.Scenario], e.Name)
		}
	}
	if len(reports) != len(shipped) {
		t.Errorf("%d scenarios ran, the example ships %d", len(reports), len(shipped))
	}
	for _, name := range shipped {
		if _, err := os.Stat(filepath.Join("scenarios", name+".yaml")); err != nil {
			t.Errorf("scenario %s is gone: %v", name, err)
		}
	}

	// What a scenario's expect: cannot say, because effects: only names what
	// must be among the executed ones. A mail to an address only an agent
	// produced is held for a person, so no notify may have been staged.
	for _, name := range seen["email_nur_aus_agent"] {
		if name == "notify" {
			t.Errorf("email_nur_aus_agent staged a mail without anyone's approval")
		}
	}
}
