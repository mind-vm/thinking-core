package diagram

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// editsOf is the node's data.edits as JSON, "" when the node offers none.
// HTML escaping is off so ">" reads as written.
func editsOf(t *testing.T, g *Graph, id string) string {
	t.Helper()
	e, ok := node(t, g, id).Data["edits"]
	if !ok {
		return ""
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(e); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(buf.String())
}

func wantEdits(t *testing.T, g *Graph, id, want string) {
	t.Helper()
	if got := editsOf(t, g, id); got != want {
		t.Errorf("%s edits:\n got %s\nwant %s", id, got, want)
	}
}

func jstr(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSpace(buf.String())
}

const bothPositions = `"add_approval":{"positions":["before","after"]}`

func TestLeadExampleEdits(t *testing.T) {
	g := gen(t, lead(t))
	wantEdits(t, g, "prüfung/branch:über Limit", `{"set_threshold":{"const":"LIMIT","line":9,"op":">","value":10000}}`)
	wantEdits(t, g, "prüfung/approval:finance", `{`+bothPositions+`,"set_deadline":{"field":"ttl","value":"2d"}}`)
	wantEdits(t, g, "rechnung/fork:1", `{"set_deadline":{"field":"timeout","value":"10m"}}`)
	wantEdits(t, g, "zahlung/wait:signal zahlungseingang", `{`+bothPositions+`,"set_deadline":{"default_for":"input.mahnfrist","field":"timeout","value":"30d"}}`)
	wantEdits(t, g, "zahlung/branch:bezahlt", "")
	wantEdits(t, g, "/agent:klassifizieren", `{`+bothPositions+`}`)
	wantEdits(t, g, "versand/effect:notify", `{`+bothPositions+`}`)
	// A step in an all() thunk has no statement of its own to put another
	// next to.
	e := editsOf(t, g, "rechnung/agent:anschreiben")
	if !strings.HasPrefix(e, `{"add_approval":{"blocked":"placement","reason":`) || strings.Contains(e, "positions") {
		t.Errorf("thunk agent edits: %s", e)
	}
	// A node that is not a step has none.
	wantEdits(t, g, "prüfung/stage:prüfung", "")
	wantEdits(t, g, "prüfung/end:1", "")
}

// blockedOf is the refusal code of op on a node, "" when it is not blocked.
func blockedOf(t *testing.T, g *Graph, id, op string) string {
	t.Helper()
	m, _ := node(t, g, id).Data["edits"].(map[string]any)
	v, _ := m[op].(map[string]any)
	s, _ := v["blocked"].(string)
	return s
}

func TestThresholdNearMisses(t *testing.T) {
	cases := []struct {
		name, code, id, want string
	}{
		{"shared const", "const L = 10;\nconst k = agent(\"klassifizieren\", {});\nif (when(\"a\", k.x > L)) return 1;\nif (when(\"b\", k.y > L)) return 2;\n", "/branch:a", BlockedSharedConstant},
		{"let", "let L = 10;\nconst k = agent(\"klassifizieren\", {});\nif (when(\"a\", k.x > L)) return 1;\n", "/branch:a", BlockedReassignable},
		{"var", "var L = 10;\nconst k = agent(\"klassifizieren\", {});\nif (when(\"a\", k.x > L)) return 1;\n", "/branch:a", BlockedReassignable},
		{"hex", "const k = agent(\"klassifizieren\", {});\nif (when(\"a\", k.x > 0x10)) return 1;\n", "/branch:a", BlockedLiteralForm},
		{"exponent", "const k = agent(\"klassifizieren\", {});\nif (when(\"a\", k.x > 1e3)) return 1;\n", "/branch:a", BlockedLiteralForm},
		{"negative", "const k = agent(\"klassifizieren\", {});\nif (when(\"a\", k.x > -5)) return 1;\n", "/branch:a", BlockedLiteralForm},
		{"bigint", "const k = agent(\"klassifizieren\", {});\nif (when(\"a\", k.x > 10n)) return 1;\n", "/branch:a", BlockedLiteralForm},
		{"and", "const k = agent(\"klassifizieren\", {});\nif (when(\"a\", k.x > 5 && k.y)) return 1;\n", "/branch:a", BlockedNotAComparison},
		{"not", "const k = agent(\"klassifizieren\", {});\nif (when(\"a\", !(k.x > 5))) return 1;\n", "/branch:a", BlockedNotAComparison},
		{"equality", "const k = agent(\"klassifizieren\", {});\nif (when(\"a\", k.x === 5)) return 1;\n", "/branch:a", BlockedNotAComparison},
		{"two numbers", "const k = agent(\"klassifizieren\", {});\nif (when(\"a\", 3 > 5)) return 1;\n", "/branch:a", BlockedNotAComparison},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := gen(t, c.code)
			if got := blockedOf(t, g, c.id, "set_threshold"); got != c.want {
				t.Errorf("blocked = %q, want %q (edits %s)", got, c.want, editsOf(t, g, c.id))
			}
		})
	}
}

func TestSharedConstantNamesTheLines(t *testing.T) {
	g := gen(t, "const L = 10;\nconst k = agent(\"klassifizieren\", {});\nif (when(\"a\", k.x > L)) return 1;\nif (when(\"b\", k.y > L)) return 2;\n")
	m := node(t, g, "/branch:a").Data["edits"].(map[string]any)["set_threshold"].(map[string]any)
	if r := m["reason"]; r != "Die Konstante L steht in den Zeilen 3, 4. Eine Änderung im Diagramm würde alle diese Stellen ändern; den Assistenten bitten." {
		t.Errorf("reason = %q", r)
	}
	// Both comparisons are blocked, not only the first one read.
	if blockedOf(t, g, "/branch:b", "set_threshold") != BlockedSharedConstant {
		t.Errorf("second branch not blocked: %s", editsOf(t, g, "/branch:b"))
	}
}

func TestThresholdOffered(t *testing.T) {
	cases := []struct{ name, cond, want string }{
		{"literal", "k.x > 7.5", `{"set_threshold":{"line":3,"op":">","value":7.5}}`},
		{"literal left", "100 >= k.x", `{"set_threshold":{"line":3,"op":">=","value":100}}`},
		{"less", "k.x < 3", `{"set_threshold":{"line":3,"op":"<","value":3}}`},
		{"const", "k.x <= L", `{"set_threshold":{"const":"L","line":1,"op":"<=","value":10}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := gen(t, "const L = 10;\nconst k = agent(\"klassifizieren\", {});\nif (when(\"a\", "+c.cond+")) return 1;\n")
			wantEdits(t, g, "/branch:a", c.want)
		})
	}
	// A condition that compares no number offers nothing, not a near miss.
	g := gen(t, "const k = agent(\"klassifizieren\", {});\nif (when(\"a\", k.x > k.y && k.z)) return 1;\n")
	wantEdits(t, g, "/branch:a", "")
}

func TestDeadlineShapes(t *testing.T) {
	approve := func(opt string) string {
		return "const ok = approve(\"finance\", {}, " + opt + ");\nif (when(\"nein\", !ok)) return 1;\n"
	}
	cases := []struct{ name, code, id, want string }{
		{"const holds ms", "const T = ms(\"3h\");\n" + approve("{ ttl: T }"), "/approval:finance", `{` + bothPositions + `,"set_deadline":{"const":"T","field":"ttl","value":"3h"}}`},
		{"const holds default", "const T = input.t ?? ms(\"3h\");\n" + approve("{ ttl: T }"), "/approval:finance", `{` + bothPositions + `,"set_deadline":{"const":"T","default_for":"input.t","field":"ttl","value":"3h"}}`},
		{"number", approve("{ ttl: 86400000 }"), "/approval:finance", `{` + bothPositions + `,"set_deadline":{"blocked":"number_deadline","reason":` + jstr(reasonNumberDeadline) + `}}`},
		{"no ttl key", approve("{}"), "/approval:finance", `{` + bothPositions + `,"set_deadline":{"blocked":"no_deadline","reason":` + jstr(reasonNoDeadline) + `}}`},
		{"no options", "const ok = approve(\"finance\", {});\nif (when(\"nein\", !ok)) return 1;\n", "/approval:finance", `{` + bothPositions + `,"set_deadline":{"blocked":"no_deadline","reason":` + jstr(reasonNoDeadline) + `}}`},
		{"sleep", "sleep(ms(\"5m\"));\n", "/wait:1", `{` + bothPositions + `,"set_deadline":{"field":"duration","value":"5m"}}`},
		{"race timeout", "race([() => agent(\"klassifizieren\", {})], { timeout: ms(\"1h\") });\n", "/fork:1", `{"set_deadline":{"field":"timeout","value":"1h"}}`},
		{"outside grammar", approve("{ ttl: ms(\"2 days\") }"), "/approval:finance", `{` + bothPositions + `}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			wantEdits(t, gen(t, c.code), c.id, c.want)
		})
	}
}

// A const read by two things is not the deadline of one node.
func TestDeadlineConstUsedTwiceIsShared(t *testing.T) {
	code := "const T = ms(\"3h\");\nconst a = approve(\"x\", {}, { ttl: T });\nconst b = approve(\"y\", {}, { ttl: T });\n"
	g := gen(t, code)
	if got := blockedOf(t, g, "/approval:x", "set_deadline"); got != BlockedSharedConstant {
		t.Errorf("blocked = %q (%s)", got, editsOf(t, g, "/approval:x"))
	}
	g = gen(t, "let T = ms(\"3h\");\nconst a = approve(\"x\", {}, { ttl: T });\n")
	if got := blockedOf(t, g, "/approval:x", "set_deadline"); got != BlockedReassignable {
		t.Errorf("blocked = %q (%s)", got, editsOf(t, g, "/approval:x"))
	}
}

func TestAddApprovalPlacement(t *testing.T) {
	const a = `const k = agent("klassifizieren", {});`
	const bare = `agent("klassifizieren", {});`
	cases := []struct {
		name, code, id string
		ok             bool
	}{
		{"body", a + "\n", "/agent:klassifizieren", true},
		{"braced if", "if (when(\"c\", input.x)) {\n  " + a + "\n}\n", "/agent:klassifizieren", true},
		{"braced else", "if (when(\"c\", input.x)) { return 1; } else {\n  " + a + "\n}\n", "/agent:klassifizieren", true},
		{"else if braced", "if (when(\"c\", input.x)) { return 1; } else if (when(\"d\", input.y)) {\n  " + a + "\n}\n", "/agent:klassifizieren", true},
		{"try body", "try {\n  " + a + "\n} catch (e) {}\n", "/agent:klassifizieren", true},
		{"catch", "try { input.x; } catch (e) {\n  " + a + "\n}\n", "/agent:klassifizieren", false},
		{"finally", "try { agent(\"anschreiben\", {}); } finally {\n  " + a + "\n}\n", "/agent:klassifizieren", false},
		{"while", "while (when(\"w\", input.x)) {\n  " + a + "\n}\n", "/agent:klassifizieren", false},
		{"for of", "for (const x of input.xs) {\n  " + a + "\n}\n", "/agent:klassifizieren", false},
		{"if in loop", "while (when(\"w\", input.x)) {\n  if (when(\"c\", input.y)) {\n    " + a + "\n  }\n}\n", "/agent:klassifizieren", false},
		{"switch", "switch (when(\"s\", input.x)) {\n  case 1:\n    " + a + "\n    break;\n}\n", "/agent:klassifizieren", false},
		{"unbraced if", "if (when(\"c\", input.x)) " + bare + "\n", "/agent:klassifizieren", false},
		{"unbraced else", "if (when(\"c\", input.x)) { return 1; } else " + bare + "\n", "/agent:klassifizieren", false},
		{"labelled", "l: {\n  " + a + "\n}\n", "/agent:klassifizieren", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := gen(t, c.code)
			var n *Node
			for _, x := range g.Nodes {
				if x.Type == kindAgent {
					n = x
				}
			}
			if n == nil {
				t.Fatalf("no agent node in %v", nodeIDs(g))
			}
			got := blockedOf(t, g, n.ID, "add_approval")
			m, _ := n.Data["edits"].(map[string]any)["add_approval"].(map[string]any)
			_, offered := m["positions"]
			if c.ok && !offered || !c.ok && (offered || got != BlockedPlacement) {
				t.Errorf("edits %s, want offered=%v", editsOf(t, g, n.ID), c.ok)
			}
		})
	}
}

func TestAddApprovalNotOnPlainCode(t *testing.T) {
	g := gen(t, "const r = helper(1);\nfunction helper(x) { return x; }\n")
	for _, n := range g.Nodes {
		if _, ok := n.Data["edits"]; ok {
			t.Errorf("%s offers %v", n.ID, n.Data["edits"])
		}
	}
}

// Compare shows ids and labels only; a threshold change behind a label
// without a number must still reach the review.
func TestCompareEdited(t *testing.T) {
	base := lead(t)
	draft := strings.Replace(base, "const LIMIT = 10000;", "const LIMIT = 15000;", 1)
	if draft == base {
		t.Fatal("fixture did not change")
	}
	c := Compare(gen(t, base), gen(t, draft))
	want := []Edited{{ID: "prüfung/branch:über Limit", Field: "threshold", Was: "10000", Now: "15000"}}
	if len(c.Edited) != 1 || c.Edited[0] != want[0] {
		t.Errorf("edited = %+v", c.Edited)
	}
	if len(c.Added)+len(c.Removed)+len(c.Relabeled) != 0 {
		t.Errorf("other changes: %+v", c)
	}

	d2 := strings.Replace(base, `ms("30d")`, `ms("45d")`, 1)
	c = Compare(gen(t, base), gen(t, d2))
	if len(c.Edited) != 1 || c.Edited[0] != (Edited{ID: "zahlung/wait:signal zahlungseingang", Field: "timeout", Was: "30d", Now: "45d"}) {
		t.Errorf("edited = %+v", c.Edited)
	}

	d3 := strings.Replace(base, "k.betrag > LIMIT", "k.betrag >= LIMIT", 1)
	c = Compare(gen(t, base), gen(t, d3))
	if len(c.Edited) != 1 || c.Edited[0].Field != "operator" || c.Edited[0].Was != ">" || c.Edited[0].Now != ">=" {
		t.Errorf("edited = %+v", c.Edited)
	}

	c = Compare(gen(t, base), gen(t, base))
	if c.Edited == nil || len(c.Edited) != 0 {
		t.Errorf("unchanged edited = %#v, want empty non-nil", c.Edited)
	}
	raw, _ := json.Marshal(Compare(nil, nil))
	if !strings.Contains(string(raw), `"edited":[]`) {
		t.Errorf("nil sides: %s", raw)
	}
}

// ---- review fixes ----

const kAgent = "const k = agent(\"klassifizieren\", {});\n"

func editsMap(t *testing.T, g *Graph, id, op string) map[string]any {
	t.Helper()
	m, _ := node(t, g, id).Data["edits"].(map[string]any)
	v, _ := m[op].(map[string]any)
	return v
}

// A name that is read or bound anywhere else is not "the" const of the
// comparison: walkAST does not reach the name of a shorthand property, so each
// of these once counted as a single use.
func TestConstNamedElsewhereIsBlocked(t *testing.T) {
	cmp := "const LIMIT = 10;\n" + kAgent + "if (when(\"a\", k.x > LIMIT)) return 1;\n"
	cases := []struct{ name, tail string }{
		{"shorthand read", "return { status: \"ok\", LIMIT };\n"},
		{"loop destructuring shadow", "for (const { LIMIT } of input.xs) { }\n"},
		{"block destructuring shadow", "{ const { LIMIT } = input; }\n"},
		{"catch destructuring shadow", "try { notify(1); } catch ({ LIMIT }) { }\n"},
		{"inner const", "{ const LIMIT = 5; notify(LIMIT); }\n"},
		{"template", "notify(`${LIMIT}`);\n"},
		{"typeof", "notify(typeof LIMIT);\n"},
		{"parameter", "function f(LIMIT) { return LIMIT; }\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := gen(t, cmp+c.tail)
			if got := blockedOf(t, g, "/branch:a", "set_threshold"); got != "shared_constant" {
				t.Errorf("blocked = %q, edits %s", got, editsOf(t, g, "/branch:a"))
			}
		})
	}
	// A property of that name is not a reference to the const.
	g := gen(t, cmp+"notify(input.LIMIT);\n")
	wantEdits(t, g, "/branch:a", `{"set_threshold":{"const":"LIMIT","line":1,"op":">","value":10}}`)
}

func TestDeadlineConstShorthandRead(t *testing.T) {
	g := gen(t, "const TTL = ms(\"2d\");\nconst ok = approve(\"finance\", {}, { ttl: TTL });\nif (when(\"nein\", !ok)) return 1;\nnotify({ TTL });\n")
	if got := blockedOf(t, g, "/approval:finance", "set_deadline"); got != "shared_constant" {
		t.Errorf("deadline blocked = %q", got)
	}
}

func TestLegacyOctalIsNotADecimal(t *testing.T) {
	g := gen(t, kAgent+"if (when(\"a\", k.x > 010000)) return 1;\n")
	if got := blockedOf(t, g, "/branch:a", "set_threshold"); got != "literal_form" {
		t.Errorf("literal: blocked = %q (%s)", got, editsOf(t, g, "/branch:a"))
	}
	g = gen(t, "const L = 010000;\n"+kAgent+"if (when(\"a\", k.x > L)) return 1;\n")
	if got := blockedOf(t, g, "/branch:a", "set_threshold"); got != "literal_form" {
		t.Errorf("const: blocked = %q (%s)", got, editsOf(t, g, "/branch:a"))
	}
	// The one leading zero that is a decimal.
	g = gen(t, kAgent+"if (when(\"a\", k.x > 0.5)) return 1;\n")
	wantEdits(t, g, "/branch:a", `{"set_threshold":{"line":2,"op":">","value":0.5}}`)
}

func TestOptionObjectShapes(t *testing.T) {
	ap := func(opt string) string {
		return "const ok = approve(\"finance\", {}, " + opt + ");\nif (when(\"nein\", !ok)) return 1;\n"
	}
	cases := []struct{ name, opt, want string }{
		{"last duplicate wins", `{ ttl: ms("1d"), ttl: ms("2d") }`, `"set_deadline":{"field":"ttl","value":"2d"}`},
		{"spread after", `{ ttl: ms("2d"), ...input.optionen }`, `"set_deadline":{"blocked":"options_unreadable","reason":` + jstr(reasonOptions) + `}`},
		{"spread before", `{ ...input.optionen, ttl: ms("2d") }`, `"set_deadline":{"blocked":"options_unreadable","reason":` + jstr(reasonOptions) + `}`},
		{"computed key", `{ ["t" + "tl"]: ms("2d"), ttl: ms("1d") }`, `"set_deadline":{"blocked":"options_unreadable","reason":` + jstr(reasonOptions) + `}`},
		{"shorthand", `{ ttl }`, `"set_deadline":{"blocked":"options_unreadable","reason":` + jstr(reasonOptions) + `}`},
		{"other shorthand is harmless", `{ foo, ttl: ms("2d") }`, `"set_deadline":{"field":"ttl","value":"2d"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code := ap(c.opt)
			if c.name == "shorthand" || c.name == "other shorthand is harmless" {
				code = "const ttl = ms(\"3h\");\nconst foo = 1;\n" + code
			}
			g := gen(t, code)
			wantEdits(t, g, "/approval:finance", `{`+bothPositions+`,`+c.want+`}`)
		})
	}
}

// Compare must see a changed number even when the node is blocked on one side
// or on both: a refusal says "the diagram cannot edit this", not "this did not
// change".
func TestEditedThroughRefusals(t *testing.T) {
	mk := func(v string) string {
		return "const L = " + v + ";\n" + kAgent +
			"if (when(\"a\", k.x > L)) return 1;\nif (when(\"b\", k.y > L)) return 2;\n"
	}
	c := Compare(gen(t, mk("10")), gen(t, mk("20")))
	want := []Edited{
		{ID: "/branch:a", Field: "threshold", Was: "10", Now: "20"},
		{ID: "/branch:b", Field: "threshold", Was: "10", Now: "20"},
	}
	if len(c.Edited) != 2 || c.Edited[0] != want[0] || c.Edited[1] != want[1] {
		t.Errorf("edited = %+v", c.Edited)
	}
	// Blocked on the draft side only: the lead example, whose LIMIT is read a
	// second time in the draft.
	base := lead(t)
	draft := strings.Replace(base, "const LIMIT = 10000;", "const LIMIT = 15000;", 1) + "\nnotify(k.email, \"s\", String(LIMIT));\n"
	c = Compare(gen(t, base), gen(t, draft))
	found := false
	for _, e := range c.Edited {
		found = found || e == Edited{ID: "prüfung/branch:über Limit", Field: "threshold", Was: "10000", Now: "15000"}
	}
	if !found {
		t.Errorf("edited = %+v", c.Edited)
	}
	// A blocked deadline const that changed.
	mkT := func(v string) string {
		return "const T = ms(\"" + v + "\");\nconst a = approve(\"x\", {}, { ttl: T });\nconst b = approve(\"y\", {}, { ttl: T });\n"
	}
	c = Compare(gen(t, mkT("1d")), gen(t, mkT("2d")))
	if len(c.Edited) != 2 || c.Edited[0] != (Edited{ID: "/approval:x", Field: "ttl", Was: "1d", Now: "2d"}) {
		t.Errorf("deadline edited = %+v", c.Edited)
	}
}

func TestReassignableNameIsTheMeasuredValue(t *testing.T) {
	g := gen(t, "let n = 0;\n"+kAgent+"n = k.x;\nif (when(\"zu oft\", n > 3)) return 1;\n")
	wantEdits(t, g, "/branch:zu oft", `{"set_threshold":{"line":4,"op":">","value":3}}`)
	// With a reassignable name alone the refusal stays.
	g = gen(t, "let L = 10;\n"+kAgent+"if (when(\"a\", k.x > L)) return 1;\n")
	if got := blockedOf(t, g, "/branch:a", "set_threshold"); got != "reassignable" {
		t.Errorf("blocked = %q", got)
	}
}

func TestDurationSpelling(t *testing.T) {
	for _, arg := range []string{"`2d`", "\"2\\u0064\""} {
		g := gen(t, "const ok = approve(\"finance\", {}, { ttl: ms("+arg+") });\nif (when(\"nein\", !ok)) return 1;\n")
		if got := blockedOf(t, g, "/approval:finance", "set_deadline"); got != "literal_form" {
			t.Errorf("%s: blocked = %q", arg, got)
		}
	}
}

func TestMultiBindingDeclaration(t *testing.T) {
	g := gen(t, "const A = 1, LIMIT = 10000;\n"+kAgent+"if (when(\"a\", k.x > LIMIT)) return A;\n")
	// A is another binding, LIMIT is read once: it is offered.
	wantEdits(t, g, "/branch:a", `{"set_threshold":{"const":"LIMIT","line":1,"op":">","value":10000}}`)
}

func TestHugeThreshold(t *testing.T) {
	g := gen(t, kAgent+"if (when(\"a\", k.x > 10000000000000000)) return 1;\n")
	if got := blockedOf(t, g, "/branch:a", "set_threshold"); got != "bad_value" {
		t.Errorf("blocked = %q", got)
	}
	g = gen(t, kAgent+"if (when(\"a\", k.x > 1000000000000000)) return 1;\n")
	if got := blockedOf(t, g, "/branch:a", "set_threshold"); got != "" {
		t.Errorf("1e15 itself must be offered, blocked = %q", got)
	}
}
