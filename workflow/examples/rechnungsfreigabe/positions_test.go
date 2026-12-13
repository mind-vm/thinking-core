package rechnungsfreigabe_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/cmd/workflow/cli"
	"github.com/mind-vm/thinking-core/workflow/diagram"
	"github.com/mind-vm/thinking-core/workflow/examples/rechnungsfreigabe/host"
)

// Each scenario's path through the code, written out by hand from workflow.js
// and the scenario's answers, as the diagram's node ids. A call is mapped by
// the position the run reports, so this holds the whole chain: the library
// rename, the wrapper offset, the suffix filter and Locate. The agent() call
// is a spawn and a wait on one line, so consecutive calls on one node are
// shown once.
var (
	// agent() is a spawn and a wait on one line, so one node; the wait inside
	// all() is the fork's, the spawn in its callback the agent's.
	start    = []string{"/agent:klassifizieren", "prüfung/stage:prüfung"}
	booking  = []string{"rechnung/stage:rechnung", "rechnung/code:createInvoice", "rechnung/agent:anschreiben", "rechnung/fork:1", "versand/stage:versand", "versand/effect:notify"}
	followup = []string{"zahlung/stage:zahlung", "zahlung/wait:signal zahlungseingang"}
	approval = []string{"prüfung/approval:finance"}
)

func path(parts ...[]string) []string {
	var out []string
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

var wantPath = map[string][]string{
	"unter_limit":              path(start, booking, followup),
	"genau_10000":              path(start, booking, followup),
	"anschreiben_scheitert":    path(start, booking, followup),
	"email_nur_aus_agent":      path(start, booking),
	"ueber_limit_freigegeben":  path(start, approval, booking, followup),
	"ueber_limit_abgelehnt":    path(start, approval),
	"freigabe_laeuft_ab":       path(start, approval),
	"nicht_bezahlt_erinnerung": path(start, booking, followup, []string{"zahlung/effect:notify"}),
}

func TestRunsMapToDiagramNodes(t *testing.T) {
	code, err := os.ReadFile("workflow.js")
	if err != nil {
		t.Fatal(err)
	}
	g, err := diagram.Generate(string(code), diagram.Options{
		Agents:  map[string]diagram.AgentInfo{"klassifizieren": {}, "anschreiben": {}},
		Effects: map[string]bool{"notify": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	caps, effects := host.New(host.Backend{})
	var stdout, stderr bytes.Buffer
	if c := cli.Run(context.Background(), []string{"simulate", "--definitions", ".", "--scenario", "scenarios"},
		&stdout, &stderr, cli.Options{Capabilities: caps, Effects: effects}); c != 0 {
		t.Fatalf("simulate exited %d:\n%s", c, stderr.String())
	}
	var reports []struct {
		Scenario string
		Runs     []struct {
			Calls []struct {
				Name  string
				Agent string
				Line  int
				Col   int
				Sites [][2]int
			}
		}
	}
	if err := json.Unmarshal(stdout.Bytes(), &reports); err != nil {
		t.Fatal(err)
	}
	for _, r := range reports {
		var got []string
		for _, c := range r.Runs[0].Calls {
			if c.Agent != "" {
				continue
			}
			if c.Name == "wf.correlate" {
				// The instance's own key, which the diagram does not draw.
				continue
			}
			var sites []diagram.Pos
			for _, s := range c.Sites {
				sites = append(sites, diagram.Pos{Line: s[0], Col: s[1]})
			}
			id, ok := g.Locate(sites)
			if !ok {
				t.Errorf("%s: %s at %d:%d (sites %v) maps to no node", r.Scenario, c.Name, c.Line, c.Col, c.Sites)
				continue
			}
			if len(got) == 0 || got[len(got)-1] != id {
				got = append(got, id)
			}
		}
		if want, ok := wantPath[r.Scenario]; !ok {
			t.Errorf("%s has no expected path", r.Scenario)
		} else if !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %q\nwant %q", r.Scenario, got, want)
		}
	}
	if len(reports) != 8 {
		t.Errorf("%d scenarios", len(reports))
	}
}
