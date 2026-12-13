package diagram

import (
	"encoding/json"
	"flag"
	"os"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func compareGolden(t *testing.T, path string, got []byte) {
	t.Helper()
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if want := readFile(t, path); string(want) != string(got) {
		t.Fatalf("%s differs from the generated output (run with -update to accept):\n%s", path, got)
	}
}

func TestLeadExampleGolden(t *testing.T) {
	code := lead(t)
	g := gen(t, code)
	env := g.Envelope(Meta{Workflow: "rechnungsfreigabe", Version: 1, CodeHash: codeHash(code)})
	raw, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	compareGolden(t, "testdata/rechnungsfreigabe.envelope.golden.json", append(raw, '\n'))
	compareGolden(t, "testdata/rechnungsfreigabe.mmd.golden", []byte(g.Mermaid()))
}

// The sequence of the lead example, written out by hand from workflow.js and
// not taken from the golden, so a regenerated golden cannot make a wrong
// diagram pass.
func TestLeadExampleShape(t *testing.T) {
	g := gen(t, lead(t))
	wantNodes(t, g,
		"/agent:klassifizieren",
		"prüfung/stage:prüfung",
		"prüfung/branch:über Limit",
		"prüfung/approval:finance",
		"prüfung/end:1",
		"rechnung/stage:rechnung",
		"rechnung/code:createInvoice",
		"rechnung/fork:1",
		"rechnung/agent:anschreiben",
		"rechnung/join:1",
		"versand/stage:versand",
		"versand/effect:notify",
		"zahlung/stage:zahlung",
		"zahlung/wait:signal zahlungseingang",
		"zahlung/branch:bezahlt",
		"zahlung/end:1",
		"zahlung/effect:notify",
		"zahlung/end:2",
	)
	wantEdges(t, g,
		"prüfung/branch:über Limit#when:über Limit->prüfung/approval:finance",
		"prüfung/branch:über Limit#else->rechnung/stage:rechnung",
		"prüfung/approval:finance#rejected->prüfung/end:1",
		"prüfung/approval:finance#approved->rechnung/stage:rechnung",
		"zahlung/branch:bezahlt#when:bezahlt->zahlung/end:1",
		"zahlung/branch:bezahlt#else->zahlung/effect:notify",
	)
	if l := edge(t, g, "prüfung/approval:finance#rejected->prüfung/end:1").Label; l != "nicht freigegeben" {
		t.Errorf("fold label = %q", l)
	}
	if len(g.Warnings) != 0 {
		t.Errorf("warnings: %v", g.Warnings)
	}
	if d := node(t, g, "rechnung/fork:1").Data; d["mode"] != "all" || d["timeout"] != `ms("10m")` {
		t.Errorf("fork data %v", d)
	}
	if d := node(t, g, "zahlung/wait:signal zahlungseingang").Data; d["signal"] != "zahlungseingang" || d["timeout"] != `input.mahnfrist ?? ms("30d")` {
		t.Errorf("wait data %v", d)
	}
	if d := node(t, g, "/agent:klassifizieren").Data; !strings.HasPrefix(d["description"].(string), "Liest einen Auftragstext") {
		t.Errorf("agent data %v", d)
	}
}
