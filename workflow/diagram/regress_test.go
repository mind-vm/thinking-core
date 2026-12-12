package diagram

import (
	"strings"
	"testing"
)

// Regressions from the adversarial review of the first version.

func TestMermaidQuotesEdgeLabels(t *testing.T) {
	for label, want := range map[string]string{
		`Betrag (brutto) über Limit`: `-->|"Betrag (brutto) über Limit"|`,
		`noch {offen}`:               `-->|"noch {offen}"|`,
		`a[1]`:                       `-->|"a[1]"|`,
		`sagt "hi"`:                  `-->|"sagt #quot;hi#quot;"|`,
	} {
		code := `if (when(` + jsString(label) + `, input.a)) { f(1); }`
		if m := gen(t, code).Mermaid(); !strings.Contains(m, want) {
			t.Errorf("%q: %s", label, m)
		}
	}
	m := gen(t, `switch (when("k", input.k)) { case "A[1]": f(1); break; }`).Mermaid()
	if !strings.Contains(m, `-->|"A[1]"|`) {
		t.Errorf("case label unquoted: %s", m)
	}
}

func jsString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, " ", ` `).Replace(s) + `"`
}

// A label is script text; a line break in it must not start a Mermaid
// statement, in a label, an edge label or the comment that names the node.
func TestMermaidCannotBeInjectedThroughLabels(t *testing.T) {
	for name, label := range map[string]string{"lf": "x\nn1 --> n4", "cr": "x\rn1 --> n4", "ls": "x n1 --> n4"} {
		t.Run(name, func(t *testing.T) {
			g := gen(t, `if (when(`+jsString(label)+`, input.a)) { f(1); }`)
			m := g.Mermaid()
			if strings.ContainsAny(m[:len(m)-1], "\r  ") {
				t.Fatalf("line break survived: %q", m)
			}
			// One comment and one definition per node, one line per edge.
			if lines := strings.Count(m, "\n"); lines != 1+2*len(g.Nodes)+len(g.Edges) {
				t.Errorf("%d lines for %d nodes and %d edges:\n%s", lines, len(g.Nodes), len(g.Edges), m)
			}
			if strings.Contains(m, "\n    n1 --> n4") {
				t.Errorf("injected an edge:\n%s", m)
			}
		})
	}
}

func TestIDsEscapeControlCharacters(t *testing.T) {
	g := gen(t, `if (when("a\nb", input.x)) { f(1); }`)
	if id := g.Nodes[0].ID; id != "/branch:a%0Ab" {
		t.Errorf("%q", id)
	}
}

func TestContinueInCatchLeavesNoDanglingEdge(t *testing.T) {
	g := gen(t, `for (const x of [1, 2]) { try { agent("anschreiben", x); } catch (e) { continue; } notify(x); }`)
	for _, e := range g.Edges {
		if strings.Contains(e.Source, "\x00") || strings.Contains(e.Target, "\x00") {
			t.Fatalf("edge from the probe: %q", e.ID)
		}
	}
	// A catch that only continues is not empty: it goes back to the loop.
	wantEdges(t, g, "/branch:bei Fehler#when:bei Fehler->/branch:const x of [1, 2]", "/agent:anschreiben#error->/branch:const x of [1, 2]")
	if !edge(t, g, "/agent:anschreiben#error->/branch:const x of [1, 2]").Back() {
		t.Error("error edge into the loop head is a back edge")
	}
}

func TestBreakInCatchIsDrawn(t *testing.T) {
	g := gen(t, `while (input.a) { try { agent("anschreiben", 1); } catch (e) { break; } }  notify(1);`)
	wantEdges(t, g, "/branch:bei Fehler#when:bei Fehler->/effect:notify", "/agent:anschreiben#error->/effect:notify")
}

func TestHashInALabelCannotForgeTheRepeatSuffix(t *testing.T) {
	g := gen(t, `
if (when("x", input.a)) { f(1); }
if (when("x", input.b)) { f(2); }
if (when("x#2", input.c)) { f(3); }`)
	wantNodes(t, g, "/branch:x", "/code:f", "/branch:x#2", "/code:f#2", "/branch:x%232", "/code:f#3", "/end:1")
}

func TestDoWhileDrawsItsConditionArm(t *testing.T) {
	g := gen(t, `let i = 0; do { i++; } while (when("mehr", i < 3)); notify(i);`)
	// The loop has nothing in it a customer cares about: it is processing.
	wantNodes(t, g, "/effect:notify", "/end:1")

	g = gen(t, `let i = 0; do { f(i); } while (when("mehr", i < 3)); notify(i);`)
	wantEdges(t, g, "/branch:mehr#when:mehr->/code:f", "/branch:mehr#else->/effect:notify")
}

func TestFinallyIsDrawnBeforeTheEnd(t *testing.T) {
	code := `try { return agent("anschreiben", 1); } finally { notify(1); }`
	g := gen(t, code)
	wantNodes(t, g, "/agent:anschreiben", "/effect:notify", "/end:1")
	wantEdges(t, g, "/agent:anschreiben#out->/effect:notify", "/effect:notify#out->/end:1")
	if id, ok := g.Locate([]Pos{posOf(t, code, "notify(")}); !ok || id != "/effect:notify" {
		t.Errorf("Locate(finally) = %q %v", id, ok)
	}

	// The normal way out of a try passes the finally too, and goes on.
	g = gen(t, `try { agent("anschreiben", 1); } finally { notify(1); } createInvoice(1);`)
	wantEdges(t, g, "/agent:anschreiben#out->/effect:notify", "/effect:notify#out->/code:createInvoice")
}

func TestErrorEdgesLeadFromTheTryBodyToTheCatch(t *testing.T) {
	g := gen(t, `
try { agent("anschreiben", 1); createInvoice(2); sleep(1); }
catch (e) { notify(1); }
f(1);`)
	wantEdges(t, g,
		"/branch:bei Fehler#when:bei Fehler->/effect:notify",
		"/agent:anschreiben#error->/effect:notify",
		"/code:createInvoice#error->/effect:notify",
		"/wait:1#error->/effect:notify")
	if l := edge(t, g, "/agent:anschreiben#error->/effect:notify").Label; l != "bei Fehler" {
		t.Errorf("label %q", l)
	}
	for _, e := range g.Edges {
		if e.SourceHandle == "error" && (strings.Contains(e.Source, "branch:") || strings.Contains(e.Source, "stage:")) {
			t.Errorf("error edge from a non-observable node: %s", e.ID)
		}
	}
	if err := validate(t, diagramJSON(t, g)); err != nil {
		t.Fatal(err)
	}
}

func TestThrowInATryGoesToTheCatch(t *testing.T) {
	g := gen(t, `
try { agent("anschreiben", 1); throw new Error("x"); }
catch (e) { notify(1); }`)
	// The throw is not an end of the run: the catch handles it.
	wantNodes(t, g, "/branch:bei Fehler", "/agent:anschreiben", "/effect:notify", "/end:1")

	g = gen(t, `try { agent("anschreiben", 1); throw new Error("x"); } catch (e) { } notify(1);`)
	wantEdges(t, g, "/agent:anschreiben#out->/effect:notify")
	wantNodes(t, g, "/agent:anschreiben", "/effect:notify", "/end:1")

	// Outside a try it still ends the run.
	g = gen(t, `agent("anschreiben", 1); throw new Error("x");`)
	if node(t, g, "/end:1").Data["throws"] == nil {
		t.Error("throw outside try")
	}
}

func TestLoopWhoseOnlyStepIsInItsConditionIsDrawn(t *testing.T) {
	code := `let n = 0; while (when("weiter", agent("anschreiben", n).ok && n < 2)) { n++; } notify(n);`
	g := gen(t, code)
	wantNodes(t, g, "/code:1", "/branch:weiter", "/effect:notify", "/end:1")
	if len(g.Warnings) == 0 {
		t.Error("a nested anchor warns")
	}
	// The condition runs again each time: the loop goes back to its box.
	wantEdges(t, g, "/branch:weiter#when:weiter->/code:1", "/code:1#out->/branch:weiter")
	if id, ok := g.Locate([]Pos{posOf(t, code, "agent(")}); !ok || id != "/code:1" {
		t.Errorf("Locate = %q %v", id, ok)
	}
}

func TestLocalFunctionHidesAPackFunction(t *testing.T) {
	code := "function notify(x) { return f(x); }\nnotify(1);"
	g := gen(t, code)
	wantNodes(t, g, "/code:1", "/end:1")
	if len(g.Warnings) != 1 || !strings.Contains(g.Warnings[0], `"notify"`) {
		t.Errorf("warnings %v", g.Warnings)
	}
	g = gen(t, "const f = (x) => x;\nf(1); notify(1);")
	wantNodes(t, g, "/code:1", "/effect:notify", "/end:1")
}

func TestCaseTestsAndTaggedTemplatesAreLocated(t *testing.T) {
	code := "switch (when(\"k\", input.k)) { case f(1): notify(1); break; }"
	g := gen(t, code)
	if id, ok := g.Locate([]Pos{posOf(t, code, "f(1)")}); !ok || id != "/branch:k" {
		t.Errorf("case test: %q %v", id, ok)
	}
	code = "const r = f`hallo`;\nnotify(r);"
	g = gen(t, code)
	wantNodes(t, g, "/code:1", "/effect:notify", "/end:1")
	if id, ok := g.Locate([]Pos{{1, 12}}); !ok || id != "/code:1" {
		t.Errorf("tagged template: %q %v", id, ok)
	}
	g = gen(t, "const d = new f(1);\nnotify(d);")
	wantNodes(t, g, "/code:1", "/effect:notify", "/end:1")
}

func TestLabelledBreakLeavesTheBlock(t *testing.T) {
	g := gen(t, `
blk: {
  agent("anschreiben", 1);
  if (when("raus", input.x)) break blk;
  createInvoice(1);
}
notify(1);`)
	wantEdges(t, g, "/branch:raus#when:raus->/effect:notify", "/code:createInvoice#out->/effect:notify")

	g = gen(t, `
outer: for (const a of input.as) {
  for (const b of input.bs) {
    agent("anschreiben", b);
    if (when("weg", input.x)) continue outer;
  }
  notify(a);
}`)
	wantEdges(t, g, "/branch:weg#when:weg->/branch:const a of input.as")
	if !edge(t, g, "/branch:weg#when:weg->/branch:const a of input.as").Back() {
		t.Error("continue outer goes back to the outer loop")
	}
}

func TestIfAfterACommentIsFoundAtItsKeyword(t *testing.T) {
	code := "if /* if verify */ (when(\"x\", input.a)) { f(1); }"
	g := gen(t, code)
	src := g.Nodes[0].Data["src"].(Src)
	if src.Line != 1 || src.Col != 1 {
		t.Errorf("src %+v", src)
	}
	g = gen(t, "/* if */ if (when(\"x\", input.a)) { f(1); }")
	if c := g.Nodes[0].Data["src"].(Src).Col; c != 10 {
		t.Errorf("col %d", c)
	}
}

func TestReturnOfAPackCallDrawsTheCall(t *testing.T) {
	code := "return createInvoice(1);"
	g := gen(t, code)
	wantNodes(t, g, "/code:createInvoice", "/end:1")
	if id, ok := g.Locate([]Pos{posOf(t, code, "createInvoice(")}); !ok || id != "/code:createInvoice" {
		t.Errorf("Locate = %q %v", id, ok)
	}
}
