package diagram

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/scriptcheck"
)

func flowOf(t testing.TB, code string) (*Graph, *dataFlow) {
	t.Helper()
	g, err := Generate(code, opts)
	if err != nil {
		t.Fatalf("Generate: %v\n%s", err, code)
	}
	df, err := analyzeDataflow(code, g)
	if err != nil {
		t.Fatalf("analyzeDataflow: %v\n%s", err, code)
	}
	return g, df
}

// show renders a tree as one line, so a test states the whole shape as a
// literal instead of walking fields.
func show(e *expr) string {
	var s string
	switch e.kind {
	case exprRef:
		s = "ref(" + e.producer.node + " v:" + e.field + e.rest + ")"
	case exprLiteral:
		s = "lit(" + e.value + ")"
	case exprConst:
		s = "const(" + e.name + "=" + e.value + ")"
	case exprVariable:
		s = fmt.Sprintf("var(%s %v)", e.name, e.lines)
	case exprDuration:
		s = "ms(" + e.value
		if len(e.inputs) > 0 {
			s += show(e.inputs[0])
		}
		return s + ")"
	case exprExpr:
		s = "expr(" + e.text
		for _, in := range e.inputs {
			s += " <- " + show(in)
		}
		return s + ")"
	default:
		parts := make([]string, len(e.inputs))
		for i, in := range e.inputs {
			parts[i] = show(in)
		}
		return e.kind + e.op + "(" + strings.Join(parts, ", ") + ")"
	}
	return s
}

func sinkShow(t *testing.T, df *dataFlow, node, pin string) string {
	t.Helper()
	s := df.sinkAt(node, pin)
	if s == nil {
		var have []string
		for _, x := range df.sinks {
			have = append(have, x.node+" "+x.pin)
		}
		t.Fatalf("no sink %s %s; have:\n%s", node, pin, strings.Join(have, "\n"))
	}
	return show(s.expr)
}

func TestLeadProducers(t *testing.T) {
	_, df := flowOf(t, lead(t))
	want := map[string]string{
		"k":        "/agent:klassifizieren",
		"rechnung": "rechnung/code:createInvoice",
		"zahlung":  "zahlung/wait:signal zahlungseingang",
		"input":    "#input",
		"ok":       "prüfung/approval:finance",
		// all([...]) hands its results out at the join.
		"ergebnis": "rechnung/join:1",
	}
	got := map[string]string{}
	for n, p := range df.producers {
		got[n] = p.node
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("producers:\n%v\nwant:\n%v", got, want)
	}
	if !df.producers["ok"].folded {
		t.Error("ok is the folded approval's answer")
	}
	if df.producers["zahlung"].line != 50 {
		t.Errorf("zahlung line = %d", df.producers["zahlung"].line)
	}
	if _, isProducer := df.producers["text"]; isProducer {
		t.Error("text is set twice and must not be a producer")
	}
}

func TestLeadConsumersOfBetrag(t *testing.T) {
	_, df := flowOf(t, lead(t))
	var got []string
	for _, s := range df.consumers("/agent:klassifizieren", "v:betrag") {
		got = append(got, s.node+" "+s.pin)
	}
	want := []string{"prüfung/branch:über Limit a:cond", "prüfung/approval:finance a:data.betrag"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("consumers of k.betrag:\n%v\nwant:\n%v", got, want)
	}
}

func TestLeadExpressions(t *testing.T) {
	_, df := flowOf(t, lead(t))
	for _, c := range []struct{ node, pin, want string }{
		{"prüfung/branch:über Limit", "a:cond", "compare>(ref(/agent:klassifizieren v:betrag), const(LIMIT=10000))"},
		{"prüfung/approval:finance", "a:role", "lit(finance)"},
		{"prüfung/approval:finance", "a:data.kunde", "ref(/agent:klassifizieren v:kunde)"},
		{"prüfung/approval:finance", "a:ttl", "ms(2d)"},
		{"/agent:klassifizieren", "a:auftrag", "ref(#input v:auftrag)"},
		{"rechnung/code:createInvoice", "a:0", "ref(/agent:klassifizieren v:)"},
		{"rechnung/fork:1", "a:timeout", "ms(10m)"},
		{"rechnung/agent:anschreiben", "a:rechnung", "ref(rechnung/code:createInvoice v:id)"},
		// text is set on lines 35 and 38: no wire from the join.
		{"versand/effect:notify", "a:2", "var(text [35 38])"},
		{"versand/effect:notify", "a:0", "ref(/agent:klassifizieren v:email)"},
		{"zahlung/wait:signal zahlungseingang", "a:timeout", "default??(ref(#input v:mahnfrist), ms(30d))"},
		// The signal's answer feeds the branch, whole.
		{"zahlung/branch:bezahlt", "a:cond", "ref(zahlung/wait:signal zahlungseingang v:)"},
		{"zahlung/end:1", "a:status", "lit(bezahlt)"},
		{"zahlung/end:1", "a:rechnung", "ref(rechnung/code:createInvoice v:id)"},
		{"prüfung/end:1", "a:status", "lit(abgelehnt)"},
	} {
		if got := sinkShow(t, df, c.node, c.pin); got != c.want {
			t.Errorf("%s %s = %s\nwant %s", c.node, c.pin, got, c.want)
		}
	}
	if want := []string{"auftrag", "mahnfrist"}; !reflect.DeepEqual(df.inputs, want) {
		t.Errorf("inputs = %v, want %v", df.inputs, want)
	}
	if v := df.variables["text"]; v == nil || !reflect.DeepEqual(v.lines, []int{35, 38}) {
		t.Errorf("text = %+v", v)
	}
}

// The approval's own two ways out are the when(): a data node "Nicht" there
// would show the same question twice (plan §9.3).
func TestFoldedApprovalHasNoConditionSink(t *testing.T) {
	_, df := flowOf(t, lead(t))
	for _, s := range df.sinks {
		if strings.HasPrefix(s.node, "prüfung/approval:finance") && s.pin == "a:cond" || s.expr.kind == exprNot {
			t.Errorf("folded when produced a sink: %s %s %s", s.node, s.pin, show(s.expr))
		}
	}
}

// The same question, not folded because something sits between the approval
// and the if, is a real branch and does read the answer.
func TestUnfoldedApprovalAnswerFeedsTheBranch(t *testing.T) {
	g, df := flowOf(t, `stage("a");
const ok = approve("finance", {x: 1});
const n = 1;
if (when("nein", !ok)) return 1;
return 2;`)
	if n := node(t, g, "a/approval:finance"); n == nil {
		t.Fatal("no approval")
	}
	if got := sinkShow(t, df, "a/branch:nein", "a:cond"); got != "not!(ref(a/approval:finance v:))" {
		t.Errorf("cond = %s", got)
	}
	if df.producers["ok"].folded {
		t.Error("ok is not folded here")
	}
}

// Columns count bytes, as the runtime reports them. A rune count would be one
// short per umlaut before the site (plan §9.4).
func TestSrcColumnsAreBytesAfterUmlauts(t *testing.T) {
	code := lead(t)
	_, df := flowOf(t, code)
	s := df.sinkAt("prüfung/branch:über Limit", "a:cond")
	line := strings.Split(code, "\n")[16]
	byteCol := strings.Index(line, "k.betrag > LIMIT") + 1
	runeCol := len([]rune(line[:byteCol-1])) + 1
	if byteCol == runeCol {
		t.Fatal("the probe line must have a multi-byte character before the site")
	}
	if got := s.expr.src; got != (Src{Line: 17, Col: byteCol, EndLine: 17, EndCol: byteCol + len("k.betrag > LIMIT")}) {
		t.Errorf("src = %+v, want col %d (runes would say %d)", got, byteCol, runeCol)
	}
	if byteCol != 25 {
		t.Errorf("byteCol = %d, the literal expectation is 25", byteCol)
	}
	// And the operands inside it.
	if got := s.expr.inputs[0].src; got.Col != 25 || got.EndCol != 33 {
		t.Errorf("k.betrag src = %+v", got)
	}
}

func TestNoWireWhereTheCodeDoesNotProveOne(t *testing.T) {
	for name, c := range map[string]struct {
		code string
		want string // what notify's first argument is
	}{
		"let": {`stage("a"); let k = agent("klassifizieren", {}); notify(k.email);`,
			"var(k [1])"},
		"second const binding": {`stage("a"); const k = agent("klassifizieren", {}); if (when("x", k.betrag)) { const k = 1; notify(k); } notify(k.email);`,
			"var(k [1])"},
		"reassigned": {"stage(\"a\");\nlet k = agent(\"klassifizieren\", {});\nk = 1;\nnotify(k.email);",
			"var(k [2 3])"},
		"parameter of the same name": {`stage("a"); const k = agent("klassifizieren", {}); const f = (k) => k; notify(k.email);`,
			"var(k [1])"},
		"literal const": {`stage("a"); const k = 5; notify(k);`,
			"const(k=5)"},
		"computed const": {`stage("a"); const k = 5 + 1; notify(k);`,
			"expr(k)"},
		"destructuring default": {`stage("a"); const {email = "x"} = agent("klassifizieren", {}); notify(email);`,
			"expr(email)"},
		"destructuring rest": {`stage("a"); const {kunde, ...rest} = agent("klassifizieren", {}); notify(rest);`,
			"expr(rest)"},
		"bracket access": {`stage("a"); const k = agent("klassifizieren", {}); notify(k["email"]);`,
			`expr(k["email"] <- ref(a/agent:klassifizieren v:))`},
		"helper function gets k": {`stage("a"); function f(x) { return x; } const k = agent("klassifizieren", {}); notify(f(k));`,
			"expr(f(k))"},
		"arithmetic": {`stage("a"); const k = agent("klassifizieren", {}); notify(k.betrag * 2);`,
			"expr(k.betrag * 2 <- ref(a/agent:klassifizieren v:betrag))"},
	} {
		t.Run(name, func(t *testing.T) {
			_, df := flowOf(t, c.code)
			var got string
			for _, s := range df.sinks {
				if strings.Contains(s.node, "notify") && s.pin == "a:0" {
					got = show(s.expr)
				}
			}
			if p := df.producers["k"]; p != nil && strings.HasPrefix(c.want, "var(") {
				t.Fatalf("k must not be a producer: %+v", p)
			}
			if got != c.want {
				t.Errorf("got %s\nwant %s", got, c.want)
			}
		})
	}
}

func TestDestructuredNamesWireToTheirFields(t *testing.T) {
	_, df := flowOf(t, `stage("a"); const {kunde, betrag: b} = agent("klassifizieren", {}); notify(kunde, b, kunde.name);`)
	for pin, want := range map[string]string{
		"a:0": "ref(a/agent:klassifizieren v:kunde)",
		"a:1": "ref(a/agent:klassifizieren v:betrag)",
		"a:2": "ref(a/agent:klassifizieren v:kunde.name)",
	} {
		if got := sinkShow(t, df, "a/effect:notify", pin); got != want {
			t.Errorf("%s = %s, want %s", pin, got, want)
		}
	}
}

func TestSpreadGivesNoWire(t *testing.T) {
	_, df := flowOf(t, `stage("a"); const k = agent("klassifizieren", {}); notify({...k}, [...k], f2(...k)); function f2() {}`)
	if got := df.consumers("a/agent:klassifizieren", "v:"); len(got) != 0 {
		t.Errorf("a spread of k wired %d sinks", len(got))
	}
	_, df = flowOf(t, `stage("a"); const k = agent("klassifizieren", {}); const a = agent("anschreiben", {...k});`)
	if got := df.consumers("a/agent:klassifizieren", "v:"); len(got) != 0 {
		t.Errorf("a spread into an agent's input wired %d sinks", len(got))
	}
	if s := df.sinkAt("a/agent:anschreiben", "a:#0"); s == nil || s.expr.kind != exprExpr || len(s.expr.inputs) != 0 {
		t.Errorf("the spread should be one text with no inputs: %+v", s)
	}
}

func TestPureNodes(t *testing.T) {
	_, df := flowOf(t, `stage("a");
const LIMIT = 5;
const k = agent("klassifizieren", {});
if (when("x", (k.betrag > LIMIT && !k.email) || k.kunde === "a")) { notify(input.frist ?? ms("1h"), ms(input.x), ms("3d"), k.a + 1, -1, null); }`)
	if got, want := sinkShow(t, df, "a/branch:x", "a:cond"),
		`or||(and&&(compare>(ref(a/agent:klassifizieren v:betrag), const(LIMIT=5)), not!(ref(a/agent:klassifizieren v:email))), compare===(ref(a/agent:klassifizieren v:kunde), lit(a)))`; got != want {
		t.Errorf("cond = %s\nwant %s", got, want)
	}
	for pin, want := range map[string]string{
		"a:0": "default??(ref(#input v:frist), ms(1h))",
		"a:1": "ms(ref(#input v:x))",
		"a:2": "ms(3d)",
		"a:3": "expr(k.a + 1 <- ref(a/agent:klassifizieren v:a))",
		"a:4": "lit(-1)",
		"a:5": "lit(null)",
	} {
		if got := sinkShow(t, df, "a/effect:notify", pin); got != want {
			t.Errorf("%s = %s, want %s", pin, got, want)
		}
	}
	if want := []string{"frist", "x"}; !reflect.DeepEqual(df.inputs, want) {
		t.Errorf("inputs = %v", df.inputs)
	}
}

// A tree deeper than maxExprDepth is one "Ausdruck", not a staircase.
func TestDeepTreeCollapses(t *testing.T) {
	_, df := flowOf(t, `stage("a"); const k = agent("klassifizieren", {});
if (when("x", !!!!!k.ok)) return 1;`)
	got := sinkShow(t, df, "a/branch:x", "a:cond")
	if want := "not!(not!(not!(not!(expr(!k.ok <- ref(a/agent:klassifizieren v:ok))))))"; got != want {
		t.Errorf("cond = %s\nwant %s", got, want)
	}
	// A value at the limit is still a value, not text.
	_, df = flowOf(t, `stage("a"); const k = agent("klassifizieren", {});
if (when("x", !!!!k.ok)) return 1;`)
	if got, want := sinkShow(t, df, "a/branch:x", "a:cond"), "not!(not!(not!(not!(ref(a/agent:klassifizieren v:ok)))))"; got != want {
		t.Errorf("cond = %s\nwant %s", got, want)
	}
}

// Everything the code check accepts and the diagram draws must also be
// analysable, and what the analysis says must point at nodes that exist.
func TestCorpusDataflowIsConsistent(t *testing.T) {
	for name, code := range corpus(t) {
		t.Run(name, func(t *testing.T) {
			checkDataflow(t, code)
		})
	}
	for _, code := range signalScripts {
		checkDataflow(t, code)
	}
	for _, code := range dataflowSeeds {
		checkDataflow(t, code)
	}
}

func checkDataflow(t testing.TB, code string) {
	t.Helper()
	g, err := Generate(code, opts)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	df, err := analyzeDataflow(code, g)
	if err != nil {
		t.Fatalf("analyzeDataflow: %v\n%s", err, code)
	}
	ids := map[string]bool{inputNode: true}
	for _, n := range g.Nodes {
		ids[n.ID] = true
	}
	seen := map[string]bool{}
	for _, s := range df.sinks {
		if !ids[s.node] {
			t.Fatalf("sink on unknown node %q\n%s", s.node, code)
		}
		s.expr.walk(func(e *expr) {
			if seen[e.id] {
				t.Fatalf("duplicate expression id %q\n%s", e.id, code)
			}
			seen[e.id] = true
			if !strings.HasPrefix(e.id, sinkID(s.node, s.pin)) {
				t.Fatalf("id %q is not under its sink %q", e.id, sinkID(s.node, s.pin))
			}
			if e.kind == exprRef && !ids[e.producer.node] {
				t.Fatalf("wire from unknown node %q\n%s", e.producer.node, code)
			}
			if e.src.Line < 1 || e.src.Col < 1 {
				t.Fatalf("bad src %+v for %s", e.src, e.text)
			}
		})
	}
}

func FuzzDataflow(f *testing.F) {
	for _, code := range nonASCIISeeds {
		f.Add(code)
	}
	for _, code := range seedScripts(f) {
		f.Add(code)
	}
	for _, code := range signalScripts {
		f.Add(code)
	}
	for _, code := range dataflowSeeds {
		f.Add(code)
	}
	agents := map[string]bool{"klassifizieren": true, "anschreiben": true}
	f.Fuzz(func(t *testing.T, code string) {
		if scriptcheck.CheckWorkflow(code, agents) != nil {
			return
		}
		checkDataflow(t, code)
	})
}

// Anything that may change a producer after its call takes its wire away: the
// diagram would otherwise say "this input is that output" about a value the
// script rewrote.
func TestWritesTakeTheWireAway(t *testing.T) {
	head := `stage("a"); const k = agent("klassifizieren", {});
`
	for name, stmt := range map[string]string{
		"assign member":            `k.betrag = 0;`,
		"increment member":         `k.betrag++;`,
		"delete member":            `delete k.betrag;`,
		"Object.assign":            `Object.assign(k, {betrag: 0});`,
		"mutating method":          `k.items.push(1);`,
		"unknown method":           `k.reset();`,
		"for-of target":            `for (k.betrag of [1]) {}`,
		"destructuring set":        `({x: k.betrag} = {x: 0});`,
		"own function":             `function h(x) { x.betrag = 0; } h(k);`,
		"own arrow":                `const h = (x) => { x.betrag = 0; }; h(k);`,
		"alias":                    `const a = k; a.betrag = 0;`,
		"defineProperty":           `Object.defineProperty(k, "betrag", {value: 0});`,
		"constructor":              `new Map([[1, k]]);`,
		"nested in function":       `const g = () => { k.betrag = 1; };`,
		"member alias, method":     `const t = k.items; t.push(1);`,
		"member alias, later":      `let t; t = k.items; t.push(1);`,
		"destructured alias":       `const {items: t} = k; t.pop();`,
		"alias in an object":       `const o = {x: k}; o.x.betrag = 0;`,
		"alias in an array":        `const arr = [k]; arr[0].betrag = 1;`,
		"alias of an alias":        `const t = k.items; const u = t; u.length = 0;`,
		"alias from a method":      `const t = k.items.slice(); t[0].x = 1;`,
		"stored by push":           `const arr = []; arr.push(k); arr[0].betrag = 1;`,
		"alias increment":          `const t = k.items; t.n++;`,
		"alias delete":             `const t = k.items; delete t.x;`,
		"returned by an arrow":     `const g = () => k.items; const t = g(); t.push(1);`,
		"returned by a function":   `function h() { return k; } h().betrag = 0;`,
		"returned through two":     `const g = () => { return [k]; }; function h() { return g(); } const t = h(); t[0].a = 1;`,
		"returned alias":           `const t = k.items; const g = function () { return t; }; g().push(1);`,
		"function in an object":    `const fs = {f: () => k}; const t = fs.f(); t.betrag = 0;`,
		"called in place":          `(() => k)().betrag = 0;`,
		"passed as an argument":    `const run = (fn) => fn(); run(() => k).betrag = 0;`,
		"returned from a function": `function mk() { return () => k; } mk()().betrag = 0;`,
		"alias to own function":    `const t = k.items; function h(x) { x.a = 1; } h(t);`,
		"for-of element":           `for (const x of k.items) { x.a = 1; }`,
		"alias for-of target":      `const t = k.items; for (t.x of [1]) {}`,
		"alias written in closure": `const t = k.items; const g = () => { t.x = 1; };`,
		"alias in a conditional":   `const t = when("x", true) ? k.items : [];  t.push(1);`,
	} {
		t.Run(name, func(t *testing.T) {
			_, df := flowOf(t, head+stmt+"\nnotify(k.betrag);")
			if p := df.producers["k"]; p != nil {
				t.Fatalf("k is still a producer: %+v", p)
			}
			if got := sinkShow(t, df, "a/effect:notify", "a:0"); got != "expr(k.betrag)" {
				t.Errorf("got %s", got)
			}
		})
	}
	// Reading is not writing.
	_, df := flowOf(t, head+`notify(k.betrag, k.email.toLowerCase(), JSON.stringify(k));`)
	for pin, want := range map[string]string{
		"a:0": "ref(a/agent:klassifizieren v:betrag)",
		"a:1": "expr(k.email.toLowerCase() <- ref(a/agent:klassifizieren v:email))",
	} {
		if got := sinkShow(t, df, "a/effect:notify", pin); got != want {
			t.Errorf("%s = %s, want %s", pin, got, want)
		}
	}
}

func TestWritesToInputTakeItsWireAway(t *testing.T) {
	for name, stmt := range map[string]string{
		"member": `input.frist = "1h";`,
		"global": `input = {frist: "1h"};`,
	} {
		t.Run(name, func(t *testing.T) {
			_, df := flowOf(t, `stage("a");
`+stmt+`
notify(input.frist);`)
			if df.producers["input"] != nil {
				t.Fatal("input is still a producer")
			}
			if got := sinkShow(t, df, "a/effect:notify", "a:0"); got != "expr(input.frist)" {
				t.Errorf("got %s", got)
			}
		})
	}
}

func TestContinueAsNewIsFedOnce(t *testing.T) {
	for code, want := range map[string]string{
		`stage("a"); const k = agent("klassifizieren", {}); return continueAsNew({a: k.email});`: "a:a",
		`{return continueAsNew({0:0})}`: "a:#0",
	} {
		_, df := flowOf(t, code)
		var pins []string
		for _, s := range df.sinks {
			pins = append(pins, s.pin)
		}
		if got := strings.Join(pins, " "); got != want {
			t.Errorf("%s\npins = %q, want %q", code, got, want)
		}
		checkDataflow(t, code)
	}
}

func TestApprovalPayloadKeysAreNotOptionPins(t *testing.T) {
	_, df := flowOf(t, `stage("a"); const k = agent("klassifizieren", {});
const ok = approve("finance", {role: k.email, ttl: 1}, {ttl: "2d"});`)
	for pin, want := range map[string]string{
		"a:role":      "lit(finance)",
		"a:ttl":       "lit(2d)",
		"a:data.role": "ref(a/agent:klassifizieren v:email)",
		"a:data.ttl":  "lit(1)",
	} {
		if got := sinkShow(t, df, "a/approval:finance", pin); got != want {
			t.Errorf("%s = %s, want %s", pin, got, want)
		}
	}
	checkDataflow(t, `stage("a"); const k = agent("klassifizieren", {});
const ok = approve("finance", {role: k.email, ttl: 1}, {ttl: "2d"});`)
}

func TestObjectKeysAreWhatTheObjectHolds(t *testing.T) {
	pins := func(df *dataFlow) string {
		var out []string
		for _, s := range df.sinks {
			if s.node == "a/agent:anschreiben" {
				out = append(out, s.pin+"="+show(s.expr))
			}
		}
		return strings.Join(out, " | ")
	}
	for name, c := range map[string]struct{ obj, want string }{
		"repeated key, last wins": {`{a: k.email, a: 1}`, "a:a=lit(1)"},
		"spread may overwrite":    {`{a: k.email, ...k}`, "a:a=expr(k.email) | a:#0=expr(...k)"},
		"unnamed are numbered":    {`{...k, ...k, 0: 1}`, "a:#0=expr(...k) | a:#1=expr(...k) | a:#2=expr(0: 1)"},
		"dots and hashes in keys": {`{a: k.betrag > 1, "a.0": 1, "#0": 2}`, "a:a=compare>(ref(a/agent:klassifizieren v:betrag), lit(1)) | a:a%2E0=lit(1) | a:%230=lit(2)"},
	} {
		t.Run(name, func(t *testing.T) {
			code := `stage("a"); const k = agent("klassifizieren", {}); agent("anschreiben", ` + c.obj + `);`
			_, df := flowOf(t, code)
			if got := pins(df); got != c.want {
				t.Errorf("got  %s\nwant %s", got, c.want)
			}
			checkDataflow(t, code)
		})
	}
}

func TestReferencesAreScoped(t *testing.T) {
	for name, c := range map[string]struct{ code, want string }{
		"outside its block": {`stage("a");
if (when("x", true)) { const j = agent("anschreiben", {}); }
notify(j.text);`, "expr(j.text)"},
		"inside its block": {`stage("a");
if (when("x", true)) { const j = agent("anschreiben", {}); notify(j.text); }`, "ref(a/agent:anschreiben v:text)"},
		"use before in the same block": {`stage("a");
notify(k.betrag);
const k = agent("klassifizieren", {});`, "expr(k.betrag)"},
	} {
		t.Run(name, func(t *testing.T) {
			_, df := flowOf(t, c.code)
			var got string
			for _, s := range df.sinks {
				if strings.Contains(s.node, "notify") && s.pin == "a:0" {
					got = show(s.expr)
				}
			}
			if got != c.want {
				t.Errorf("got %s want %s", got, c.want)
			}
		})
	}
}

func TestEveryOtherBindingIsAVariable(t *testing.T) {
	for name, c := range map[string]struct{ code, want string }{
		"for header":               {"stage(\"a\");\nfor (let i = 0; i < 2; i++) {\n notify(i);\n}", "var(i [2])"},
		"catch":                    {"stage(\"a\");\ntry { sleep(1); } catch (e) {\n notify(e);\n}", "var(e [2])"},
		"parameter":                {"stage(\"a\");\nconst f = (p) => p;\nnotify(p);", "var(p [2])"},
		"for of":                   {"stage(\"a\");\nfor (const x of [1]) {\n notify(x);\n}", "var(x [2])"},
		"destructuring assignment": {"stage(\"a\");\nlet a = 1;\n[a] = [2];\nnotify(a);", "var(a [2 3])"},
	} {
		t.Run(name, func(t *testing.T) {
			_, df := flowOf(t, c.code)
			var got string
			for _, s := range df.sinks {
				if strings.Contains(s.node, "notify") && s.pin == "a:0" {
					got = show(s.expr)
				}
			}
			if got != c.want {
				t.Errorf("got %s want %s", got, c.want)
			}
		})
	}
}

// dataflowSeeds are scripts that once broke an id or a wire.
var dataflowSeeds = []string{
	`stage("a"); const k = agent("klassifizieren", {}); const t = k.items; const {items: u} = k; const o = {x: k}; const arr = [k]; t.push(1); u.pop(); o.x.a = 1; arr[0].b = 2; for (const e of k.items) { e.c = 3; } notify(k.betrag);`,
	`{return continueAsNew({0:0})}`,
	`stage("a"); const k = agent("klassifizieren", {}); const ok = approve("finance", {role: k.email, ttl: 1}, {ttl: "2d"});`,
	`stage("a"); const k = agent("klassifizieren", {}); agent("anschreiben", {a: k.betrag > 1, "a.0": 1, a: 2, ...k});`,
	`stage("a"); const k = agent("klassifizieren", {}); k.betrag++; delete k.x; Object.assign(k, {}); for (k.a of []) {} ({x: k.b} = {x: 1}); notify(k);`,
}

// Reading through an alias, or rebinding it, changes nothing it was bound from.
func TestReadOnlyAliasesKeepTheWire(t *testing.T) {
	for name, stmt := range map[string]string{
		"read a member":                             `const b = k.betrag; const c = k.items; notify(b, c.length, c[0]);`,
		"rebind the alias":                          `let t = k.items; t = 5;`,
		"destructure a read":                        `const {items: t} = k; notify(t.length);`,
		"function reads and returns something else": `const g = () => k.betrag > 1; const t = g(); notify(t);`,
		"function returns an unrelated value":       `function h() { const n = k.items.length; return n + 1; } h().x = 1;`,
		"inner function returns k":                  `function h() { const f = () => k; return 5; } const t = h(); t.x = 1;`,
		"thunk that only reads k":                   `all([() => agent("anschreiben", {b: k.betrag})]);`,
		"object around k":                           `const o = {x: k}; notify(o.x.betrag);`,
	} {
		t.Run(name, func(t *testing.T) {
			_, df := flowOf(t, `stage("a"); const k = agent("klassifizieren", {});
`+stmt+"\nnotify(k.betrag);")
			if df.producers["k"] == nil {
				t.Fatal("k lost its wire to a read")
			}
			var got string
			for _, s := range df.sinks {
				if strings.HasPrefix(s.node, "a/effect:notify") && s.expr.text == "k.betrag" {
					got = show(s.expr)
				}
			}
			if got != "ref(a/agent:klassifizieren v:betrag)" {
				t.Errorf("got %q", got)
			}
		})
	}
}
