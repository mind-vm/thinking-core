package workflow

import (
	"reflect"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/diagram"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

func posResult(t *testing.T, code string) scenario.Result {
	t.Helper()
	sc, err := scenarioOf(code)
	if err != nil {
		t.Fatal(err)
	}
	res := newSimRig(t).one(sc, draftOf(t, sc), "")
	if res.Status != scenario.StatusCompleted {
		t.Fatalf("status %s: %s", res.Status, res.Failure)
	}
	return res
}

type seenBranch struct {
	node, label string
	value       bool
}

// seenBranches is what a consumer does with the log: each entry through the
// diagram's own idea of where a when() is.
func seenBranches(t *testing.T, g *diagram.Graph, bs []scenario.BranchEntry) []seenBranch {
	t.Helper()
	var out []seenBranch
	for _, b := range bs {
		w, ok := g.WhenAt(diagram.Pos{Line: b.Line, Col: b.Col})
		if !ok {
			t.Fatalf("when(%q) at %d:%d is no branch of the diagram", b.Label, b.Line, b.Col)
		}
		out = append(out, seenBranch{w.Node, b.Label, b.Value})
	}
	return out
}

// The runtime's position of a when() and the generator's are one: the "(" of
// the call, in bytes, in the author's code, so a log entry finds its branch.
func TestBranchLog_PositionsMatchTheDiagram(t *testing.T) {
	// "ä" before the call moves its column by two bytes; the first line is a
	// call so the log's line is not the first.
	code := "const k = crm.lookup(\"1\");\nconst s = \"ä\"; if (when(\"gefunden\", k.id === \"K-7\")) {\n  mailEffect(k.email);\n}\nswitch (when(\"art\", k.id)) {\n  case \"K-7\":\n    break;\n}\nreturn 1;"
	res := posResult(t, code)
	g := posGraph(t, code)
	got := seenBranches(t, g, res.Branches)
	want := []seenBranch{{"/branch:gefunden", "gefunden", true}, {"/branch:art", "art", true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("branches = %+v, want %+v (%+v)", got, want, res.Branches)
	}
	if res.Branches[0].Line != 2 || res.Branches[0].Col != 25 {
		t.Errorf("the first when is at %d:%d, want 2:25", res.Branches[0].Line, res.Branches[0].Col)
	}
}

// A workflow of more than a hundred lines maps as well as a short one: the
// wrapper's lines are not the author's.
func TestBranchLog_LongWorkflow(t *testing.T) {
	code := strings.Repeat("// padding\n", 130) + "const k = crm.lookup(\"1\");\nif (when(\"x\", k.id)) {\n  return 2;\n}\nreturn 1;"
	res := posResult(t, code)
	if len(res.Branches) != 1 || res.Branches[0].Line != 132 {
		t.Fatalf("branches = %+v, want one on line 132", res.Branches)
	}
	seenBranches(t, posGraph(t, code), res.Branches)
}

// A when() in a loop is evaluated every pass and logs each outcome once, and
// one made inside a helper is found at the helper's own line.
func TestBranchLog_LoopAndHelper(t *testing.T) {
	code := "function big(n) {\n  return when(\"gross\", n > 1);\n}\nfor (const n of [1, 2, 3, 4]) {\n  if (when(\"zahl\", n > 2)) {\n    crm.lookup(String(n));\n  }\n}\nreturn big(5);"
	res := posResult(t, code)
	var loops []bool
	for _, b := range res.Branches {
		if b.Label == "zahl" {
			loops = append(loops, b.Value)
		}
	}
	if !reflect.DeepEqual(loops, []bool{false, true}) {
		t.Errorf("the loop's when logged %v, want one entry per outcome [false true]", loops)
	}
	var helper *scenario.BranchEntry
	for i := range res.Branches {
		if res.Branches[i].Label == "gross" {
			helper = &res.Branches[i]
		}
	}
	if helper == nil || helper.Line != 2 || !helper.Value {
		t.Errorf("the helper's when = %+v, want line 2, true", helper)
	}
}

// A script that waited runs again from the top, and the log is the last
// execution's: it holds the branches before and after the wait, once.
func TestBranchLog_AfterAWait(t *testing.T) {
	code := "const k = crm.lookup(\"1\");\nif (when(\"vor\", k.id === \"K-7\")) {\n  sleep(ms(\"1h\"));\n}\nif (when(\"nach\", true)) {\n  return 2;\n}\nreturn 1;"
	res := posResult(t, code)
	var labels []string
	for _, b := range res.Branches {
		labels = append(labels, b.Label)
	}
	if !reflect.DeepEqual(labels, []string{"vor", "nach"}) {
		t.Errorf("log = %v, want [vor nach]", labels)
	}
}
