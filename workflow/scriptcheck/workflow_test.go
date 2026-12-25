package scriptcheck

import (
	"strconv"
	"strings"
	"testing"
)

var wfAgents = map[string]bool{"klassifizieren": true, "anschreiben": true}

// rechnungsfreigabe is the Fachkonzept §10 example the 2.3 way: no await, no
// call(), when() around every condition, and sleep plus a status read where
// the sketch had signal().
const rechnungsfreigabe = `
const k = agent("klassifizieren", { auftrag: input.auftrag });
stage("prüfung");
if (when("Betrag über 10000", k.betrag > 10000)) {
  const ok = approve("finance", { betrag: k.betrag, kunde: k.kunde });
  if (when("nicht freigegeben", !ok)) return { status: "abgelehnt" };
}
const [rechnung, text] = all([
  () => createInvoice(k),
  () => agent("anschreiben", { kunde: k.kunde }),
]);
stage("versand");
notify(k.email, text.body, { invoice: rechnung.id });
sleep(input.mahnfrist ?? ms("30d"));
const zahlung = zahlungsstatus(rechnung.id);
return { status: when("bezahlt", zahlung.bezahlt) ? "bezahlt" : "offen" };
`

// One accepted and one refused script per rule of Phase 2.3 decision 4.
// line is the line of the offending construct in code (1-based).
var wfRules = []struct {
	rule     string
	ok       string
	bad      string
	badLine  int
	wantText string
}{
	{"library names are the library's",
		"const wf = 1; log(wf);",
		"const x = 1;\n__wfBranch(\"a\", true);", 2, "keeps for itself"},
	{"library names as a property",
		"const o = { a: 1 }; log(o.a);",
		"const o = {};\no.__wfBranchBegin();", 2, "keeps for itself"},
	{"library names as a string",
		"log(\"wf\");",
		"const o = {};\nlog(o[\"__wfBranch\"]);", 2, "belong to the workflow library"},
	{"literal first argument",
		"agent(\"klassifizieren\", {}); approve(`finance`, {}); stage(\"a\"); if (when(\"x\", 1)) {}",
		"const n = \"klassifizieren\";\nagent(n, {});", 2, "string written out"},
	{"literal first argument of review",
		"const r = review(\"sales\", { a: 1 }, { edit: [\"a\"] }); log(r.data);",
		"const n = \"sales\";\nreview(n, { a: 1 });", 2, "string written out"},
	{"review has data",
		"all([() => review(\"sales\", { a: 1 })]);",
		"\nreview(\"sales\");", 2, "the data the person reads"},
	{"review inside a function",
		"review(\"sales\", { a: 1 });",
		"\nfunction f() { return review(\"sales\", { a: 1 }); }", 2, "cannot be called inside a function"},
	{"literal first argument of when",
		"if (when(\"big\", 1 > 0)) {}",
		"const l = \"big\";\nif (when(l, 1 > 0)) {}", 2, "string written out"},
	{"builtin not aliased",
		"const r = agent(\"klassifizieren\", {});",
		"\nconst a = agent;\n", 2, "only be called by name"},
	{"builtin not passed as a value",
		"[1].forEach(x => log(x));",
		"[\"klassifizieren\"].map(agent);", 1, "only be called by name"},
	{"builtin not shadowed",
		"const agents = 1; log(agents);",
		"function approve(x) { return true }", 1, "only be called by name"},
	{"builtin property is not the builtin",
		"const o = { agent: 1, stage: 2 }; log(o.agent, o.when);",
		"const o = { agent };", 1, "only be called by name"},
	{"agent declared",
		"agent(\"anschreiben\", {});",
		"\nagent(\"unbekannt\", {});", 2, "Declared: anschreiben, klassifizieren"},
	{"stage at top level",
		"stage(\"a\");\nstage(\"b\");",
		"if (when(\"x\", 1)) {\n stage(\"a\");\n}", 2, "top level"},
	{"stage not in a function",
		"stage(\"a\");",
		"function f() { stage(\"a\") }\nf();", 1, "top level"},
	{"stage not an expression",
		"stage(\"a\");",
		"const s = stage(\"a\");", 1, "top level"},
	{"agent not in a function",
		"const r = agent(\"anschreiben\", {});",
		"function f() { return agent(\"anschreiben\", {}) }\nf();", 1, "inside a function"},
	{"approve not in a function",
		"approve(\"finance\", {});",
		"const f = () => approve(\"finance\", {});", 1, "inside a function"},
	{"agent in a thunk",
		"all([() => agent(\"anschreiben\", {}), () => approve(\"finance\", {})]);",
		"all([() => agent(\"anschreiben\", {})]);\nrace([() => wrap(agent(\"anschreiben\", {}))]);", 2, "inside a function"},
	{"all not nested in a function",
		"all([() => f()]);",
		"function g() { return all([() => f()]) }", 1, "top level of the script"},
	{"all takes an array literal",
		"race([() => f(), () => g()], { timeout: ms(\"1h\") });",
		"const ts = [() => f()];\nall(ts);", 2, "array written out"},
	{"all thunks are arrows with one call",
		"all([() => f(1, 2)]);",
		"all([() => { f(); g(); }]);", 1, "single call"},
	{"all thunk takes no parameters",
		"all([() => f()]);",
		"all([x => f(x)]);", 1, "no parameters"},
	{"all thunk is not a function expression",
		"all([() => f()]);",
		"all([function () { return f() }]);", 1, "single call"},
	{"all not nested",
		"all([() => f()]); race([() => g()]);",
		"all([() => race([() => f()])]);", 1, "nested"},
	{"if test is when",
		"if (when(\"a\", x)) {} else if (when(\"b\", y)) {}",
		"if (x > 1) {}", 1, "must be written as when("},
	{"else-if test is when",
		"if (when(\"a\", x)) {} else if (when(\"b\", y)) {}",
		"if (when(\"a\", x)) {}\nelse if (y) {}", 2, "must be written as when("},
	{"switch discriminant is when",
		"switch (when(\"kind\", k.kind)) { case 1: break; }",
		"switch (k.kind) { case 1: break; }", 1, "switch must be written as when("},
	{"ternary test is when",
		"const r = when(\"big\", n > 1) ? 1 : 2;",
		"const r = n > 1 ? 1 : 2;", 1, "?: must be written as when("},
	{"loops are exempt",
		"for (const x of xs) { if (when(\"gerade\", x % 2 === 0)) { log(x) } }\nwhile (n < 3) { n++ }",
		"for (const x of xs) { if (x) { log(x) } }", 1, "must be written as when("},
	{"when takes label and condition",
		"if (when(\"a\", x)) {}",
		"if (when(\"a\")) {}", 1, "label and a condition"},
	{"continueAsNew as return",
		"if (when(\"many\", n > 100)) { return continueAsNew({ n: 0 }); }",
		"continueAsNew({});", 1, "return continueAsNew"},
	{"continueAsNew not in a function",
		"return continueAsNew({});",
		"function f() { return continueAsNew({}) }\nf();", 1, "return continueAsNew"},
	{"continueAsNew not an operand",
		"return continueAsNew({});",
		"return [continueAsNew({})];", 1, "return continueAsNew"},
	{"no await",
		"const k = agent(\"anschreiben\", {});",
		"\nconst k = await agent(\"anschreiben\", {});", 2, "await is not available"},
	{"no async",
		"const f = () => 1;",
		"const f = async () => 1;", 1, "async"},
	{"no async function",
		"function f() { return 1 }",
		"async function f() { return 1 }", 1, "async"},
	{"no generators",
		"function f() { return 1 }",
		"function* f() { yield 1 }", 1, "async functions and generators"},
	{"no answer",
		"return { a: 1 };",
		"answer({ a: 1 });", 1, "answer is not available"},
	{"no done",
		"return 1;",
		"done();", 1, "done is not available"},
	{"no exit",
		"return 1;",
		"exit();", 1, "exit is not available"},
	{"no state",
		"const o = { state: 1 }; log(o.state, input.state);",
		"state.n = 1;", 1, "state is not available"},
	{"no call",
		"createInvoice({});",
		"call(\"createInvoice\", {});", 1, "there is no call()"},
	{"correlate takes one key, which is data",
		"correlate(invoice.id);\ncorrelate(\"INV-\" + input.n);\nfunction h(k) { correlate(k); }\nh(1);",
		"correlate();", 1, "exactly one argument"},
	{"correlate takes no second argument",
		"correlate(input.k);",
		"correlate(input.k, 2);", 1, "exactly one argument"},
	{"correlate is a builtin, not a value",
		"correlate(input.k);",
		"const c = correlate;\nc(input.k);", 1, "workflow builtin"},
	{"version takes no arguments and may stand anywhere",
		"if (when(\"new from v3\", version() >= 3)) {}\nfunction h() { return version(); }\nh();",
		"version(3);", 1, "no arguments"},
	{"version is a builtin, not a value",
		"log(version());",
		"const v = version;\nlog(v());", 1, "workflow builtin"},
	{"signal takes a literal name",
		"signal(\"zahlungseingang\");",
		"const n = \"z\";\nsignal(n);", 2, "must be a string written out"},
	{"signal name has a shape",
		"signal(\"a.b-c_1\");",
		"signal(\"a b\");", 1, "signal name"},
	{"signal name is not too long",
		"signal(\"" + strings.Repeat("a", 64) + "\");",
		"signal(\"" + strings.Repeat("a", 65) + "\");", 1, "signal name"},
	{"signal takes a timeout object",
		"signal(\"a\", { timeout: ms(\"1d\") });\nsignal(\"b\", { timeout: input.t ?? ms(\"30d\") });\nsignal(\"c\");",
		"signal(\"a\", 5);", 1, "options object"},
	{"signal takes only the timeout option",
		"signal(\"a\", { timeout: 5 });",
		"signal(\"a\", { ttl: 5 });", 1, "options object"},
	{"signal takes no more than two arguments",
		"signal(\"a\", {});",
		"signal(\"a\", {}, 1);", 1, "one or two arguments"},
	{"signal is a step, not a helper",
		"signal(\"a\");",
		"const f = () => signal(\"a\");\nf();", 1, "inside a function"},
	{"signal is not an all/race branch",
		"all([() => agent(\"klassifizieren\", 1)]);",
		"all([() => signal(\"a\")]);", 1, "cannot be a branch"},
	{"signal is not a branch through ||",
		"const r = signal(\"a\") || input.x;",
		"const r = input.x || signal(\"a\");", 1, "right side of ||"},
	{"signal is a builtin, not a value",
		"const o = { signal: 1 }; log(o.signal);",
		"const f = signal;", 1, "workflow builtin"},
	{"no globalThis alias",
		"const g = { agent: 1 }; log(g.agent);",
		"const f = globalThis[\"agent\"];\nf(\"klassifizieren\", 1);", 1, "called only by name"},
	{"no globalThis reference",
		"const g = { globalThis: 1 }; log(g.globalThis);",
		"const g = globalThis;", 1, "globalThis is not available"},
	{"no destructuring from globalThis",
		"const { a } = input;",
		"const { agent: a } = globalThis;", 1, "called only by name"},
	{"no this at the top",
		"const o = { f(v) { return v.y } };\nconst h = () => 1;",
		"const g = this;", 1, "global object"},
	{"no this inside an arrow",
		"const f = (o) => o.x;",
		"const f = () => this.x;", 1, "global object"},
	{"no this inside a plain function",
		"function f(o) { return o.x }",
		"const g = (function(){ return this })();", 1, "global object"},
	{"no this inside a method, which can be called detached",
		"const o = { f(v) { return v } };",
		"const o = { m() { return this } };\nconst m = o.m;", 1, "global object"},
	{"no computed lookup of a builtin",
		"const o = {}; log(o[\"other\"], o.agent);",
		"const f = o[\"agent\"];", 1, "reaches a workflow builtin"},
	{"no destructuring of a builtin",
		"const { betrag } = input;",
		"const { agent: a } = input;", 1, "pulls a workflow builtin"},
	{"no destructuring of a quoted builtin",
		"const { \"betrag\": b } = input;",
		"const { \"agent\": a } = input;", 1, "pulls a workflow builtin"},
	{"no destructuring of a computed builtin",
		"const { [\"betrag\"]: b } = input;",
		"const { [\"agent\"]: a } = input;", 1, "pulls a workflow builtin"},
	{"no branch through ||",
		"const r = agent(\"klassifizieren\", 1) || input.x;",
		"const r = input.x || agent(\"klassifizieren\", 2);", 1, "right side of ||"},
	{"no branch through &&",
		"const r = agent(\"klassifizieren\", 1) && input.x;",
		"const r = input.x && approve(\"finance\", 2);", 1, "right side of ||"},
	{"no branch through ??",
		"const r = input.x ?? 1;",
		"const r = input.x ?? all([() => f()]);", 1, "right side of ||"},
	{"no branch through ||=",
		"let r = 1; r ||= input.x;",
		"let r = 0; r ||= agent(\"klassifizieren\", 2);", 1, "right side of ||"},
	{"no with",
		"return 1;",
		"with ({}) { agent(\"klassifizieren\", 1) }", 1, "with is not available"},
	{"syntax error is refused",
		"return 1;",
		"const = ;", 1, "syntax error"},
}

func TestCheckWorkflowRules(t *testing.T) {
	for _, r := range wfRules {
		t.Run(r.rule+"/accepted", func(t *testing.T) {
			if err := CheckWorkflow(r.ok, wfAgents); err != nil {
				t.Fatalf("rejected: %v", err)
			}
		})
		t.Run(r.rule+"/refused", func(t *testing.T) {
			err := CheckWorkflow(r.bad, wfAgents)
			if err == nil {
				t.Fatalf("accepted:\n%s", r.bad)
			}
			if !strings.HasPrefix(err.Error(), "line "+strconv.Itoa(r.badLine)+":") {
				t.Errorf("want line %d, got %q", r.badLine, err)
			}
			if !strings.Contains(err.Error(), r.wantText) {
				t.Errorf("want %q in %q", r.wantText, err)
			}
		})
	}
}

func TestCheckWorkflowRechnungsfreigabe(t *testing.T) {
	if err := CheckWorkflow(rechnungsfreigabe, wfAgents); err != nil {
		t.Fatalf("the lead example is refused: %v", err)
	}
}

// The §10 sketch as written is exactly what 2.3 refuses, and the first
// complaint must be one a author can act on.
func TestCheckWorkflowRefusesTheOriginalSketch(t *testing.T) {
	sketch := "const k = await agent(\"klassifizieren\", { auftrag: input.auftrag });\nstage(\"prüfung\");"
	err := CheckWorkflow(sketch, wfAgents)
	if err == nil || !strings.HasPrefix(err.Error(), "line 1: await") {
		t.Fatalf("got %v", err)
	}
}

func TestCheckWorkflowNilAgentsRefusesEveryAgent(t *testing.T) {
	err := CheckWorkflow("agent(\"klassifizieren\", {});", nil)
	if err == nil || !strings.Contains(err.Error(), "(none)") {
		t.Fatalf("got %v", err)
	}
}

func TestSignalsListsTheNamesTheCodeWaitsFor(t *testing.T) {
	got, err := Signals("const a = signal(\"zahlung\");\nif (when(\"x\", a.ok)) { signal(\"storno\", {timeout: 5}); }\nsignal(\"zahlung\");\nconst o = { signal: 1 };")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "storno,zahlung" {
		t.Fatalf("signals = %v", got)
	}
	none, err := Signals("return 1;")
	if err != nil || none == nil || len(none) != 0 {
		t.Fatalf("no signals = %#v, %v, want an empty list that is not nil", none, err)
	}
	if _, err := Signals("const = ;"); err == nil {
		t.Fatal("a script that does not parse has no list of signals")
	}
}

// The wrapper's first line is longer for the async parse, so an offset taken
// from the plain prefix would land eight bytes early in a script that uses
// await (which the check then refuses, but the parse must still be right).
func TestCodeOffset_BothWrappers(t *testing.T) {
	for _, code := range []string{"const a = 1;\nconst b = foo(2);", "const a = await 1;\nconst b = foo(2);"} {
		prog, body, err := ParseWorkflow(code)
		if err != nil {
			t.Fatal(err)
		}
		decl := body.List[1]
		got := code[CodeOffset(prog, decl.Idx0()):CodeOffset(prog, decl.Idx1())]
		if got != "const b = foo(2)" {
			t.Errorf("span of the second statement = %q", got)
		}
	}
}
