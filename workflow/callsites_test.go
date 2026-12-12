package workflow

import (
	"reflect"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/diagram"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// posRun simulates a workflow given as code and returns its calls. The packs
// are the rig's: crm.lookup (answered by the scenario) and mailEffect.
// scenarioOf is a workflow given as code, with crm.lookup answered.
func scenarioOf(code string) (*scenario.Scenario, error) {
	return scenario.Parse([]byte(`
name: positions
definition:
  id: pos
  kind: workflow
  agents: [thinker]
  packs: [crm.lookup, mailEffect]
  allow_irreversible: [mailEffect]
  code: |
` + indent(code, "    ") + `
input: {}
agents:
  thinker: { error: "the model is down" }
functions:
  crm.lookup: { returns: { id: "K-7", email: "a@b.example" } }
`))
}

func posRun(t *testing.T, code string) []scenario.CallEntry {
	t.Helper()
	sc, err := scenarioOf(code)
	if err != nil {
		t.Fatal(err)
	}
	res := newSimRig(t).one(sc, draftOf(t, sc), "")
	if res.Status != scenario.StatusCompleted {
		t.Fatalf("status %s: %s", res.Status, res.Failure)
	}
	return res.Calls
}

func indent(s, pre string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = pre + l
	}
	return strings.Join(lines, "\n")
}

func posGraph(t *testing.T, code string) *diagram.Graph {
	t.Helper()
	g, err := diagram.Generate(code, diagram.Options{
		Effects: map[string]bool{"mailEffect": true},
		Packs:   map[string]bool{"crm.lookup": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// nodeOf is what a consumer does with a report entry: its sites into the
// diagram.
func nodeOf(t *testing.T, g *diagram.Graph, c scenario.CallEntry) string {
	t.Helper()
	var sites []diagram.Pos
	for _, s := range c.Sites {
		sites = append(sites, diagram.Pos{Line: s[0], Col: s[1]})
	}
	id, ok := g.Locate(sites)
	if !ok {
		t.Fatalf("%s at %d:%d (sites %v) maps to no node", c.Name, c.Line, c.Col, c.Sites)
	}
	return id
}

func TestCallPositions_ShortWorkflowAndNonASCII(t *testing.T) {
	// "ä" is two bytes, so the call after it is a column further along than
	// the editor shows; the diagram's anchor counts the same bytes.
	code := "stage(\"prüfung\");\nconst s = \"ä\"; const k = crm.lookup(\"1\");\nmailEffect(k.email);\nreturn 1;"
	calls := posRun(t, code)
	g := posGraph(t, code)
	want := map[string][3]any{
		"wf.stage":   {1, 6, "prüfung/stage:prüfung"},
		"crm.lookup": {2, 37, "prüfung/code:1"},
		"mailEffect": {3, 11, "prüfung/effect:mailEffect"},
	}
	for _, c := range calls {
		w, ok := want[c.Name]
		if !ok {
			t.Fatalf("unexpected call %s", c.Name)
		}
		if c.Line != w[0] || c.Col != w[1] {
			t.Errorf("%s at %d:%d, want %d:%d", c.Name, c.Line, c.Col, w[0], w[1])
		}
		if id := nodeOf(t, g, c); id != w[2] {
			t.Errorf("%s in %q, want %q", c.Name, id, w[2])
		}
		delete(want, c.Name)
	}
	if len(want) != 0 {
		t.Errorf("calls not seen: %v", want)
	}
}

// The suffix's closing call sits on the line after the author's last. The
// core's own filter cannot drop it (it is inside the code it was given), and
// a frame there must not be read as a call on a line that does not exist.
func TestCallPositions_LongWorkflowEveryLineMaps(t *testing.T) {
	code := strings.Repeat("// padding\n", 130) + "stage(\"x\");\nconst k = crm.lookup(\"1\");\nreturn k.id;"
	for _, c := range posRun(t, code) {
		if len(c.Sites) == 0 {
			t.Fatalf("%s has no sites", c.Name)
		}
		wantLine := map[string]int{"wf.stage": 131, "crm.lookup": 132}[c.Name]
		if c.Line != wantLine {
			t.Errorf("%s on line %d, want %d", c.Name, c.Line, wantLine)
		}
		if len(c.Sites) != 1 {
			t.Errorf("%s sites = %v, want the call alone (the wrapper's frame dropped)", c.Name, c.Sites)
		}
		for _, s := range c.Sites {
			if s[0] > 132 {
				t.Errorf("%s has a site past the code's last line: %v", c.Name, c.Sites)
			}
		}
	}
}

// A call made through the workflow library (all() runs its callbacks) must
// report the author's frames only: the callback and the all() call, not the
// library function between them.
func TestCallPositions_LibraryFramesAbsent(t *testing.T) {
	code := "const r = all([() => crm.lookup(\"1\")], {});\nreturn r;"
	calls := posRun(t, code)
	var seen bool
	for _, c := range calls {
		if c.Name != "crm.lookup" {
			continue
		}
		seen = true
		want := [][2]int{{1, 32}, {1, 14}}
		if !reflect.DeepEqual(c.Sites, want) {
			t.Errorf("sites = %v, want %v (callback, then all)", c.Sites, want)
		}
	}
	if !seen {
		t.Fatal("no crm.lookup call")
	}
}

func TestAuthorSites(t *testing.T) {
	// 3 author lines: wrapped, they are lines 2..4, the suffix is line 5.
	code := "a\nb\nc"
	got := AuthorSites(code, [][2]int{{1, 5}, {2, 6}, {4, 7}, {5, 1}})
	// The sandbox subtracts its own wrapper line; the workflow prefix is the
	// first line of what is left, and the suffix frame the one after the code.
	want := [][2]int{{1, 6}, {3, 7}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	// A lone \r ends a line for goja, so this is two lines and the suffix
	// frame is on the third; counting only \n would keep it.
	if got := AuthorSites("a\rb", [][2]int{{2, 1}, {3, 1}, {4, 1}}); !reflect.DeepEqual(got, [][2]int{{1, 1}, {2, 1}}) {
		t.Errorf("lone CR: %v", got)
	}
}
