package diagram

import (
	"strings"
	"testing"
)

func TestShapeIfElse(t *testing.T) {
	g := gen(t, `
const k = agent("klassifizieren", {});
if (when("groß", k.n > 1)) { agent("anschreiben", {}); } else { notify(1); }
createInvoice(k);`)
	wantNodes(t, g, "/agent:klassifizieren", "/branch:groß", "/agent:anschreiben", "/effect:notify", "/code:createInvoice", "/end:1")
	wantEdges(t, g,
		"/branch:groß#when:groß->/agent:anschreiben",
		"/branch:groß#else->/effect:notify",
		"/agent:anschreiben#out->/code:createInvoice",
		"/effect:notify#out->/code:createInvoice")
	if edge(t, g, "/branch:groß#when:groß->/agent:anschreiben").Label != "groß" {
		t.Error("when edge has no label")
	}
	if edge(t, g, "/branch:groß#else->/effect:notify").Label != "" {
		t.Error("else edge must not carry a label")
	}
	if node(t, g, "/effect:notify").Layout.Order != 1 || node(t, g, "/agent:anschreiben").Layout.Order != 0 {
		t.Error("layout.order is the arm index")
	}
}

func TestShapeIfWithoutElseFallsThroughElseHandle(t *testing.T) {
	g := gen(t, `if (when("x", input.a)) { agent("anschreiben", {}); } createInvoice(1);`)
	wantEdges(t, g, "/branch:x#else->/code:createInvoice", "/agent:anschreiben#out->/code:createInvoice")
}

func TestShapeElseIfChains(t *testing.T) {
	g := gen(t, `if (when("a", 1)) { f(1); } else if (when("b", 2)) { g(2); } else { notify(3); }`)
	wantEdges(t, g, "/branch:a#else->/branch:b", "/branch:b#when:b->/code:g", "/branch:b#else->/effect:notify")
}

func TestShapeSwitch(t *testing.T) {
	g := gen(t, `
switch (when("art", input.art)) {
  case "a": f(1); break;
  case "b":
  case "c": g(2);
  default: notify(3);
}
createInvoice(1);`)
	wantEdges(t, g,
		"/branch:art#when:a->/code:f",
		"/branch:art#when:b->/code:g", // empty case runs into the next
		"/branch:art#when:c->/code:g",
		"/code:g#out->/effect:notify", // no break: falls through
		"/branch:art#else->/effect:notify",
		"/code:f#out->/code:createInvoice",
		"/effect:notify#out->/code:createInvoice")
}

func TestShapeLoops(t *testing.T) {
	cases := map[string]struct{ code, branch string }{
		"while":    {`while (input.n < 3) { agent("anschreiben", {}); }`, "/branch:input.n < 3"},
		"for-of":   {`for (const x of input.xs) { agent("anschreiben", {}); }`, "/branch:const x of input.xs"},
		"for":      {`for (let i = 0; i < 3; i++) { agent("anschreiben", {}); }`, "/branch:i < 3"},
		"do-while": {`do { agent("anschreiben", {}); } while (input.again);`, "/branch:input.again"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			g := gen(t, c.code)
			br := node(t, g, c.branch)
			if br.Data["loop"] != name {
				t.Errorf("data.loop = %v", br.Data["loop"])
			}
			var back int
			for _, e := range g.Edges {
				if e.Back() {
					back++
				}
			}
			if back != 1 {
				t.Errorf("back edges = %d, want 1", back)
			}
			if name == "do-while" {
				wantEdges(t, g, c.branch+"#when:input.again->/agent:anschreiben")
			}
			wantEdges(t, g, c.branch+"#else->/end:1")
		})
	}
	g := gen(t, `while (input.n < 3) { agent("anschreiben", {}); }`)
	wantEdges(t, g, "/agent:anschreiben#out->/branch:input.n < 3")
	if !edge(t, g, "/agent:anschreiben#out->/branch:input.n < 3").Back() {
		t.Error("loop edge is not marked back")
	}
	if r := node(t, g, "/branch:input.n < 3").Layout.Rank; r != 0 {
		t.Errorf("rank ignores back edges: %d", r)
	}
}

func TestShapeLoopWithoutStepsIsProcessing(t *testing.T) {
	g := gen(t, `let n = 0; while (n < 3) { n++; } for (const x of input.xs) { log(x); } createInvoice(1);`)
	wantNodes(t, g, "/code:1", "/code:createInvoice", "/end:1")
	if calls := node(t, g, "/code:1").Data["calls"].([]string); len(calls) != 1 || calls[0] != "log" {
		t.Errorf("calls %v", calls)
	}
}

func TestShapeTry(t *testing.T) {
	empty := gen(t, `try { agent("anschreiben", {}); } catch (e) { }`)
	wantNodes(t, empty, "/agent:anschreiben", "/end:1")

	full := gen(t, `try { agent("anschreiben", {}); } catch (e) { notify(1); }`)
	wantNodes(t, full, "/branch:bei Fehler", "/agent:anschreiben", "/effect:notify", "/end:1")
	if node(t, full, "/branch:bei Fehler").Data["catch"] != true {
		t.Error("data.catch")
	}
	wantEdges(t, full, "/branch:bei Fehler#else->/agent:anschreiben", "/branch:bei Fehler#when:bei Fehler->/effect:notify")
}

func TestShapeAllRace(t *testing.T) {
	g := gen(t, `
all([() => agent("anschreiben", {}), () => createInvoice(1)], { timeout: ms("10m") });
race([() => agent("klassifizieren", {})]);
all([]);`)
	wantNodes(t, g, "/fork:1", "/agent:anschreiben", "/code:createInvoice", "/join:1", "/fork:2", "/agent:klassifizieren", "/join:2", "/fork:3", "/join:3", "/end:1")
	f := node(t, g, "/fork:1").Data
	if f["mode"] != "all" || f["timeout"] != `ms("10m")` {
		t.Errorf("fork %v", f)
	}
	if node(t, g, "/fork:2").Data["mode"] != "race" {
		t.Error("race mode")
	}
	if _, ok := node(t, g, "/fork:2").Data["timeout"]; ok {
		t.Error("no timeout written, none shown")
	}
	wantEdges(t, g, "/fork:1#out->/agent:anschreiben", "/fork:1#out->/code:createInvoice", "/code:createInvoice#out->/join:1", "/fork:3#out->/join:3")
	if node(t, g, "/code:createInvoice").Layout.Order != 1 {
		t.Error("branch order")
	}
}

func TestShapeApprovalFoldAndNoFold(t *testing.T) {
	fold := gen(t, `
const ok = approve("finance", {}, { ttl: ms("2d") });
if (when("nein", !ok)) { return 1; } else { notify(1); }
createInvoice(1);`)
	wantNodes(t, fold, "/approval:finance", "/end:1", "/effect:notify", "/code:createInvoice", "/end:2")
	wantEdges(t, fold, "/approval:finance#rejected->/end:1", "/approval:finance#approved->/effect:notify")
	if edge(t, fold, "/approval:finance#rejected->/end:1").Label != "nein" {
		t.Error("fold label")
	}
	if node(t, fold, "/approval:finance").Data["ttl"] != `ms("2d")` {
		t.Error("ttl")
	}

	pos := gen(t, `const ok = approve("finance", {}); if (when("ja", ok)) { notify(1); }`)
	wantEdges(t, pos, "/approval:finance#approved->/effect:notify", "/approval:finance#rejected->/end:1")
	if edge(t, pos, "/approval:finance#approved->/effect:notify").Label != "ja" {
		t.Error("positive fold label")
	}

	// A condition on something else than the approval result is a branch of
	// its own, and the approval's two handles both lead on.
	no := gen(t, `const ok = approve("finance", {}); if (when("sonst", input.x)) { notify(1); }`)
	wantNodes(t, no, "/approval:finance", "/branch:sonst", "/effect:notify", "/end:1")
	wantEdges(t, no, "/approval:finance#approved->/branch:sonst", "/approval:finance#rejected->/branch:sonst")

	bare := gen(t, `approve("finance", {}); notify(1);`)
	wantEdges(t, bare, "/approval:finance#approved->/effect:notify", "/approval:finance#rejected->/effect:notify")
}

func TestShapeEnds(t *testing.T) {
	ret := gen(t, `if (when("x", input.a)) { return { a: 1 }; } throw new Error("kaputt");`)
	wantNodes(t, ret, "/branch:x", "/end:1", "/end:2")
	if node(t, ret, "/end:1").Data["result"] != `{ a: 1 }` {
		t.Error("result")
	}
	if node(t, ret, "/end:2").Data["throws"] != `new Error("kaputt")` {
		t.Errorf("throws %v", node(t, ret, "/end:2").Data)
	}
	for _, n := range ret.Nodes {
		if n.Type == kindEnd && len(edgesFrom(ret, n.ID)) != 0 {
			t.Errorf("%s has an outgoing edge", n.ID)
		}
	}

	fall := gen(t, `createInvoice(1);`)
	wantNodes(t, fall, "/code:createInvoice", "/end:1")

	cont := gen(t, `if (when("viele", input.n > 100)) { return continueAsNew({ n: 0 }); }`)
	e := node(t, cont, "/end:1")
	if e.Data["continue"] != true || e.Data["result"] != `{ n: 0 }` {
		t.Errorf("continueAsNew end %v", e.Data)
	}

	empty := gen(t, ``)
	wantNodes(t, empty, "/end:1")

	dead := gen(t, `return 1; agent("anschreiben", {});`)
	wantNodes(t, dead, "/end:1")
}

func edgesFrom(g *Graph, id string) []*Edge {
	var out []*Edge
	for _, e := range g.Edges {
		if e.Source == id {
			out = append(out, e)
		}
	}
	return out
}

func TestShapeNestedAnchorBecomesCodeWithWarning(t *testing.T) {
	g := gen(t, "const x = f(agent(\"anschreiben\", {}));\nnotify(1);")
	wantNodes(t, g, "/code:1", "/effect:notify", "/end:1")
	if len(g.Warnings) != 1 || !strings.Contains(g.Warnings[0], "Zeile 1") {
		t.Fatalf("warnings %v", g.Warnings)
	}
	// ... and the agent call is still found, inside that box.
	id, ok := g.Locate([]Pos{posOf(t, "const x = f(agent(\"anschreiben\", {}));", "agent(")})
	if !ok || id != "/code:1" {
		t.Errorf("Locate = %q, %v", id, ok)
	}
	env := g.Envelope(Meta{})
	if len(env.Meta.Warnings) != 1 {
		t.Error("warnings not in meta")
	}

	cond := gen(t, `if (when("x", agent("anschreiben", {}).ok)) { notify(1); }`)
	wantNodes(t, cond, "/code:1", "/branch:x", "/effect:notify", "/end:1")
}

func TestShapeHelperIsOpaque(t *testing.T) {
	code := "function helper() { return createInvoice(1); }\nconst r = helper();\nnotify(r);"
	g := gen(t, code)
	// The helper's body draws nothing; its call is processing.
	wantNodes(t, g, "/code:1", "/effect:notify", "/end:1")
}

func TestShapeProcessingRuns(t *testing.T) {
	g := gen(t, `
const a = input.xs.map(x => x + 1);
const b = 5;
const c = a.concat([1]);
notify(1);
const d = a.join(",");`)
	wantNodes(t, g, "/code:1", "/effect:notify", "/code:2", "/end:1")
	if len(g.Nodes[0].Data["calls"].([]string)) != 2 {
		t.Errorf("calls %v", g.Nodes[0].Data["calls"])
	}
}

func TestGenerateRefusesWhatTheCheckRefuses(t *testing.T) {
	for _, code := range []string{`const n = "x"; agent(n, {});`, `agent("unbekannt", {});`, `const = ;`, `if (input.x) {}`} {
		if _, err := Generate(code, opts); err == nil {
			t.Errorf("accepted %q", code)
		}
	}
}

// version() reads the run's own number: it is not a step, so a script that
// switches on it draws the same diagram as one that switches on anything else.
func TestShapeVersionHasNoNode(t *testing.T) {
	g := gen(t, `if (when("new from v3", version() >= 3)) { agent("anschreiben", {}); } createInvoice(1);`)
	wantNodes(t, g, "/branch:new from v3", "/agent:anschreiben", "/code:createInvoice", "/end:1")
}
