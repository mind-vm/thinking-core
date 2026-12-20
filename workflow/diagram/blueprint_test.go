package diagram

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// leadOpts is opts with the output schema of the real klassifizieren.json, so
// the pins of the lead example are the ones a served workflow has.
func leadOpts(t testing.TB) Options {
	t.Helper()
	var def struct {
		Output json.RawMessage `json:"output_schema"`
	}
	if err := json.Unmarshal(readFile(t, "../examples/rechnungsfreigabe/klassifizieren.json"), &def); err != nil {
		t.Fatal(err)
	}
	o := opts
	o.Agents = map[string]AgentInfo{}
	for k, v := range opts.Agents {
		o.Agents[k] = v
	}
	a := o.Agents["klassifizieren"]
	a.Output = def.Output
	o.Agents["klassifizieren"] = a
	return o
}

func leadBlueprint(t testing.TB) *Blueprint {
	t.Helper()
	bp, err := BlueprintOf(lead(t), leadOpts(t))
	if err != nil {
		t.Fatal(err)
	}
	return bp
}

func bpNodeOf(t testing.TB, bp *Blueprint, id string) *BPNode {
	t.Helper()
	for i := range bp.Nodes {
		if bp.Nodes[i].ID == id {
			return &bp.Nodes[i]
		}
	}
	t.Fatalf("no node %q", id)
	return nil
}

func hasBPEdge(bp *Blueprint, id string) bool {
	for _, e := range bp.Edges {
		if e.ID == id {
			return true
		}
	}
	return false
}

// ---- schema ----

// blueprintSchema is the copy of Flowit's schema (0.7.0) as it is: pins are
// closed, so a key the Blueprint invents on a pin fails; fields are open, so
// our src on a field passes, as the editor ignores what it does not know.
func blueprintSchema(t testing.TB) *jsonschema.Schema {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(readFile(t, "testdata/flowit.schema.json"), &doc); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(doc)
	d, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("bp.schema.json", d); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile("bp.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func validateBlueprintRaw(t testing.TB, raw []byte) error {
	t.Helper()
	v, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	return blueprintSchema(t).Validate(v)
}

func validateBlueprint(t testing.TB, bp *Blueprint) error {
	t.Helper()
	raw, err := json.Marshal(bp)
	if err != nil {
		t.Fatal(err)
	}
	return validateBlueprintRaw(t, raw)
}

func TestBlueprintValidatesAgainstFlowit(t *testing.T) {
	if err := validateBlueprint(t, leadBlueprint(t)); err != nil {
		t.Fatal(err)
	}
}

// The validator must be able to say no to the data of a blueprint node, or the
// test above proves nothing about pins.
func TestBlueprintSchemaRejectsBrokenNodes(t *testing.T) {
	raw, _ := json.Marshal(leadBlueprint(t))
	// The first node of a type: the frames come first, then the blueprint nodes.
	mutateType := func(typ string, f func(n map[string]any)) []byte {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		for _, n := range m["nodes"].([]any) {
			if n := n.(map[string]any); n["type"] == typ {
				f(n)
				b, _ := json.Marshal(m)
				return b
			}
		}
		t.Fatalf("no node of type %s", typ)
		return nil
	}
	mutate := func(f func(n map[string]any)) []byte { return mutateType("blueprint", f) }
	cases := map[string][]byte{
		"pin without dataType": mutate(func(n map[string]any) {
			delete(n["data"].(map[string]any)["pins"].([]any)[0].(map[string]any), "dataType")
		}),
		"pin kind": mutate(func(n map[string]any) {
			n["data"].(map[string]any)["pins"].([]any)[0].(map[string]any)["kind"] = "both"
		}),
		"foreign pin key": mutate(func(n map[string]any) {
			n["data"].(map[string]any)["pins"].([]any)[0].(map[string]any)["colour"] = "red"
		}),
		"no title":   mutate(func(n map[string]any) { delete(n["data"].(map[string]any), "title") }),
		"bad colour": mutate(func(n map[string]any) { n["data"].(map[string]any)["color"] = "mauve" }),
		"bad frame colour": mutateType(FrameType, func(n map[string]any) {
			n["data"].(map[string]any)["color"] = "secondary"
		}),
	}
	for name, b := range cases {
		if validateBlueprintRaw(t, b) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// ---- the lead example, written out by hand ----

type fieldAt struct {
	node, pin string
	f         BPField
	bind      BPBind
}

func fieldsOf(bp *Blueprint) []fieldAt {
	var out []fieldAt
	for _, n := range bp.Nodes {
		for _, f := range n.Data.Fields {
			out = append(out, fieldAt{n.ID, f.Pin, f, n.Data.Bind[f.Pin]})
		}
	}
	return out
}

// Exactly the four values the diagram may change, each bound to the change it
// submits. The expectations come from workflow.js, not from the golden.
func TestBlueprintLeadFields(t *testing.T) {
	bp := leadBlueprint(t)
	want := []fieldAt{
		{"#const:LIMIT", "v", BPField{Kind: "number", Initial: 10000.0}, BPBind{"set_threshold", "prüfung/branch:über Limit"}},
		{"prüfung/approval:finance", "a:ttl", BPField{Kind: "text", Initial: "2d"}, BPBind{"set_deadline", "prüfung/approval:finance"}},
		{"rechnung/fork:1", "a:timeout", BPField{Kind: "text", Initial: "10m"}, BPBind{"set_deadline", "rechnung/fork:1"}},
		{"#zahlung/wait:signal zahlungseingang#timeout", "a:1", BPField{Kind: "text", Initial: "30d"}, BPBind{"set_deadline", "zahlung/wait:signal zahlungseingang"}},
	}
	all := fieldsOf(bp)
	if len(all) != len(want) {
		t.Fatalf("%d fields, want %d: %+v", len(all), len(want), all)
	}
	for i, w := range want {
		var g fieldAt
		for _, x := range all {
			if x.node == w.node && x.pin == w.pin {
				g = x
			}
		}
		if g.node != w.node || g.pin != w.pin || g.f.Kind != w.f.Kind || g.f.Initial != w.f.Initial || g.bind != w.bind || g.f.Readonly || g.f.Hint != "" {
			t.Errorf("field %d = %+v, want %+v", i, g, w)
		}
		if g.f.Src == nil {
			t.Errorf("field %d has no src", i)
		}
		if v := bpNodeOf(t, bp, g.node).Data.Values[g.pin]; v != w.f.Initial {
			t.Errorf("field %d value %v, initial %v", i, v, w.f.Initial)
		}
	}
	// add_approval is an action of the node, not a field.
	if a := bpNodeOf(t, bp, "rechnung/agent:anschreiben").Data.Actions; len(a) != 1 || a[0].Op != "add_approval" || a[0].Blocked != "placement" || a[0].Hint == "" || len(a[0].Positions) != 0 {
		t.Errorf("anschreiben actions = %+v", a)
	}
	if a := bpNodeOf(t, bp, "/agent:klassifizieren").Data.Actions; len(a) != 1 || a[0].Blocked != "" || strings.Join(a[0].Positions, ",") != "before,after" {
		t.Errorf("klassifizieren actions = %+v", a)
	}
}

func pinIDs(n *BPNode, kind, dataType string, exec bool) []string {
	var out []string
	for _, p := range n.Data.Pins {
		if p.Kind == kind && (p.DataType == "exec") == exec && (dataType == "" || p.DataType == dataType) {
			out = append(out, p.ID)
		}
	}
	return out
}

func TestBlueprintLeadPinsAndWires(t *testing.T) {
	bp := leadBlueprint(t)
	k := bpNodeOf(t, bp, "/agent:klassifizieren")
	// The schema's order, then the whole value (createInvoice(k) reads it).
	if got := strings.Join(pinIDs(k, "source", "", false), ","); got != "v:kunde,v:betrag,v:email,v:" {
		t.Errorf("agent outputs = %s", got)
	}
	for id, typ := range map[string]string{"v:kunde": "string", "v:betrag": "number", "v:email": "string"} {
		if p := k.pin(id); p == nil || p.DataType != typ {
			t.Errorf("%s = %+v, want %s", id, p, typ)
		}
	}
	for _, id := range []string{
		// The condition reads the amount and the constant through a compare.
		"d:/agent:klassifizieren#v:betrag->#prüfung/branch:über Limit#cond#a:0",
		"d:#const:LIMIT#v:->#prüfung/branch:über Limit#cond#a:1",
		"d:#prüfung/branch:über Limit#cond#v:->prüfung/branch:über Limit#a:cond",
		// The approval's payload keys sit under data.
		"d:/agent:klassifizieren#v:betrag->prüfung/approval:finance#a:data.betrag",
		"d:/agent:klassifizieren#v:kunde->prüfung/approval:finance#a:data.kunde",
		// The signal feeds the branch.
		"d:zahlung/wait:signal zahlungseingang#v:->zahlung/branch:bezahlt#a:cond",
		// The Mahnfrist: input ?? 30d, into the wait's timeout.
		"d:#input#v:mahnfrist->#zahlung/wait:signal zahlungseingang#timeout#a:0",
		"d:#zahlung/wait:signal zahlungseingang#timeout#v:->zahlung/wait:signal zahlungseingang#a:timeout",
		"d:#input#v:auftrag->/agent:klassifizieren#a:auftrag",
		// text is a variable: a node with a wire out, none in.
		"d:#var:text#v:->versand/effect:notify#a:2",
	} {
		if !hasBPEdge(bp, id) {
			t.Errorf("missing wire %s", id)
		}
	}
	v := bpNodeOf(t, bp, "#var:text")
	if len(pinIDs(v, "target", "", false)) != 0 || !strings.Contains(v.Data.Description, "35 und 38") {
		t.Errorf("variable node = %+v", v.Data)
	}
	// No wire to a variable from the join: the diagram cannot say which line
	// a reader sees.
	for _, e := range bp.Edges {
		if e.Target == "#var:text" {
			t.Errorf("wire into the variable: %s", e.ID)
		}
	}
	// The folded approval: its two ways out are the question, so no "Nicht"
	// node is drawn on it.
	for _, n := range bp.Nodes {
		if strings.HasPrefix(n.ID, "#prüfung/approval") || n.Data.Kind == exprNot {
			t.Errorf("a node for the folded when(): %s", n.ID)
		}
	}
	if p := bpNodeOf(t, bp, "prüfung/approval:finance"); p.pin("v:") != nil {
		t.Errorf("a folded approval has no value pin")
	}
	// Literals written in place have no node; with no field they are in the label.
	e := bpNodeOf(t, bp, "prüfung/end:1")
	if e.Data.Values["a:status"] != "abgelehnt" || e.pin("a:status").Label != "status: abgelehnt" {
		t.Errorf("end = %+v", e.Data)
	}
	for _, n := range bp.Nodes {
		if n.Data.Kind == exprLiteral {
			t.Errorf("literal node %s", n.ID)
		}
	}
}

// The columns of a data node are bytes, with an umlaut before them: the
// condition of "über Limit" starts at byte column 25, not at character 24.
func TestBlueprintSrcColumnsAreBytes(t *testing.T) {
	bp := leadBlueprint(t)
	c := bpNodeOf(t, bp, "#prüfung/branch:über Limit#cond")
	if c.Data.Src == nil || c.Data.Src.Line != 17 || c.Data.Src.Col != 25 {
		t.Errorf("src = %+v", c.Data.Src)
	}
	if n := bpNodeOf(t, bp, "prüfung/branch:über Limit"); n.Data.Src == nil || n.Data.Src.Col != 1 {
		t.Errorf("exec src = %+v", n.Data.Src)
	}
	// A tooltip names the place, and the text, of what the pin takes.
	if p := bpNodeOf(t, bp, "prüfung/branch:über Limit").pin("a:cond"); p.Description != "Zeile 17, Spalte 25: k.betrag > LIMIT" {
		t.Errorf("description = %q", p.Description)
	}
}

func TestBlueprintIDsCannotCollide(t *testing.T) {
	// A second notify in the stage: the node under its argument 2 must not take
	// the id the second notify has ("…notify#2").
	code := `
const k = agent("klassifizieren", { auftrag: input.auftrag });
notify(k.email, "a", "x" + k.kunde);
notify(k.email, "b", "y" + k.kunde);
return { status: "ok" };`
	g := gen(t, code)
	bp, err := BlueprintOf(code, opts)
	if err != nil {
		t.Fatal(err)
	}
	if bad := blueprintInvariants(g, bp); len(bad) > 0 {
		t.Fatal(bad)
	}
	flow := map[string]bool{}
	for _, id := range nodeIDs(g) {
		flow[id] = true
	}
	// Both exist, side by side: the second notify and the node under the
	// argument 2 of the first ("#" + "/effect:notify" + "#2").
	if !flow["/effect:notify#2"] || bpNodeOf(t, bp, "#/effect:notify#2").Data.Kind != exprExpr {
		t.Fatalf("setup: flow nodes %v", nodeIDs(g))
	}
	if bpNodeOf(t, bp, "/effect:notify#2").Data.Kind != kindEffect {
		t.Error("the second notify was taken over")
	}
}

// Fork branches share one handle; with Flowit's default of 1 one more
// connection in the editor deletes all of them.
func TestBlueprintForkMaxConnections(t *testing.T) {
	code := `
const rs = all([() => agent("klassifizieren", { auftrag: input.a }), () => agent("anschreiben", { x: input.b }), () => agent("anschreiben", { x: input.c })]);
return { status: rs.length };`
	bp, err := BlueprintOf(code, opts)
	if err != nil {
		t.Fatal(err)
	}
	f := bpNodeOf(t, bp, "/fork:1")
	if p := f.pin("out"); p == nil || p.MaxConnections != 3 {
		t.Fatalf("fork out = %+v", p)
	}
	if bad := blueprintInvariants(gen(t, code), bp); len(bad) > 0 {
		t.Fatal(bad)
	}
	// The lead example has one thunk: one branch, stated.
	if p := bpNodeOf(t, leadBlueprint(t), "rechnung/fork:1").pin("out"); p.MaxConnections != 1 {
		t.Errorf("single branch = %+v", p)
	}
}

// Safety rule, with literal expectations (not a regenerated golden): a
// constant two comparisons read is shown, read-only, with why.
func TestBlueprintSharedConstantIsReadonly(t *testing.T) {
	code := `
const LIMIT = 100;
const k = agent("klassifizieren", { auftrag: input.auftrag });
if (when("hoch", k.betrag > LIMIT)) { return { status: 1 }; }
if (when("tief", k.betrag < LIMIT)) { return { status: 2 }; }
return { status: 3 };`
	bp, err := BlueprintOf(code, opts)
	if err != nil {
		t.Fatal(err)
	}
	fs := fieldsOf(bp)
	if len(fs) != 1 || fs[0].node != "#const:LIMIT" {
		t.Fatalf("fields = %+v", fs)
	}
	f := fs[0].f
	if !f.Readonly || !strings.Contains(f.Hint, "4") || !strings.Contains(f.Hint, "5") || f.Initial != 100.0 {
		t.Errorf("field = %+v", f)
	}
	// Both comparisons read the one node.
	for _, id := range []string{"d:#const:LIMIT#v:->#/branch:hoch#cond#a:1", "d:#const:LIMIT#v:->#/branch:tief#cond#a:1"} {
		if !hasBPEdge(bp, id) {
			t.Errorf("missing %s", id)
		}
	}
}

// A literal threshold with no constant is a field on the comparison, and a
// refused one stays visible, read-only, with the reason.
func TestBlueprintLiteralThreshold(t *testing.T) {
	code := `
const k = agent("klassifizieren", { auftrag: input.auftrag });
if (when("hoch", k.betrag > 500)) { return { status: 1 }; }
if (when("riesig", k.betrag > 1e4)) { return { status: 2 }; }
return { status: 3 };`
	bp, err := BlueprintOf(code, opts)
	if err != nil {
		t.Fatal(err)
	}
	fs := fieldsOf(bp)
	if len(fs) != 2 {
		t.Fatalf("fields = %+v", fs)
	}
	if f := fs[0]; f.node != "#/branch:hoch#cond" || f.pin != "a:1" || f.f.Initial != 500.0 || f.f.Readonly || f.bind.Op != "set_threshold" || f.bind.Node != "/branch:hoch" {
		t.Errorf("first = %+v", f)
	}
	if f := fs[1]; !f.f.Readonly || f.f.Hint == "" || f.bind.Node != "/branch:riesig" {
		t.Errorf("second = %+v", f)
	}
}

func TestBlueprintSchemaWarnings(t *testing.T) {
	code := `
const k = agent("klassifizieren", { auftrag: input.auftrag });
notify(k.iban, "x", "y");
return { status: "ok" };`
	bp, err := BlueprintOf(code, leadOpts(t))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(bp.Warnings, "|"); got != "Zeile 3: k.iban ist nicht im Ausgabe-Schema von klassifizieren." {
		t.Errorf("warnings = %q", got)
	}
	// The read still has its pin and its wire: the code does read it.
	if p := bpNodeOf(t, bp, "/agent:klassifizieren").pin("v:iban"); p == nil {
		t.Error("no pin for the field the code reads")
	}
	// Without a schema every read is unchecked, and the agent has the whole value.
	bp, err = BlueprintOf(code, opts)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(bp.Warnings, "|"); !strings.Contains(got, "kein Ausgabe-Schema") {
		t.Errorf("warnings = %q", got)
	}
	if p := bpNodeOf(t, bp, "/agent:klassifizieren").pin("v:"); p == nil || p.DataType != "object" {
		t.Errorf("no whole-value pin: %+v", p)
	}
}

func TestOutputFieldsKeepTheSchemasOrder(t *testing.T) {
	fs, ok := outputFields(json.RawMessage(`{"type":"object","required":["b"],"properties":{"z":{"type":"string"},"a":{"type":["integer","null"]},"m":{"type":"integer","description":"d"}}}`))
	if !ok || len(fs) != 3 || fs[0].name != "z" || fs[1].name != "a" || fs[2].name != "m" || fs[1].typ != "any" || fs[2].typ != "number" || fs[2].desc != "d" {
		t.Errorf("fields = %+v ok=%v", fs, ok)
	}
	for _, bad := range []string{``, `null`, `[]`, `{"type":"object"}`, `{"properties":{}}`, `{"properties":`} {
		if _, ok := outputFields(json.RawMessage(bad)); ok {
			t.Errorf("%q: pins from nothing", bad)
		}
	}
}

// The Blueprint reads the diagram's own graph: FlowJSON and the envelope do
// not move because it exists. (The envelope golden is compared in
// TestLeadExampleGolden; this holds the Graph itself.)
func TestBlueprintLeavesTheGraphAlone(t *testing.T) {
	code := lead(t)
	before := string(diagramJSON(t, gen(t, code)))
	if _, err := BlueprintOf(code, leadOpts(t)); err != nil {
		t.Fatal(err)
	}
	if after := string(diagramJSON(t, gen(t, code))); after != before {
		t.Error("the diagram changed")
	}
}

func TestBlueprintOfRefusesWhatGenerateRefuses(t *testing.T) {
	if _, err := BlueprintOf(`const x = ;`, opts); err == nil {
		t.Error("a script the check refuses has a Blueprint")
	}
}

func TestBlueprintGolden(t *testing.T) {
	code := lead(t)
	bp := leadBlueprint(t)
	raw, err := json.MarshalIndent(bp.Envelope(Meta{Workflow: "rechnungsfreigabe", Version: 1, CodeHash: codeHash(code)}), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	compareGolden(t, "testdata/rechnungsfreigabe.blueprint.golden.json", append(raw, '\n'))
}

// A folded approval has no value pin: its answer is its two ways out, so a
// later read of it has nothing to take a wire from, and none is drawn.
func TestBlueprintFoldedApprovalHasNoValueWire(t *testing.T) {
	code := `
const ok = approve("finance", { x: 1 }, { ttl: ms("1d") });
if (when("nicht freigegeben", !ok)) return { status: "abgelehnt" };
return { status: "ok", freigabe: ok };`
	g := gen(t, code)
	bp, err := BlueprintOf(code, opts)
	if err != nil {
		t.Fatal(err)
	}
	if bad := blueprintInvariants(g, bp); len(bad) > 0 {
		t.Fatal(bad)
	}
	if bpNodeOf(t, bp, "/approval:finance").pin("v:") != nil {
		t.Error("value pin on a folded approval")
	}
	for _, e := range bp.Edges {
		if strings.HasPrefix(e.ID, "d:") && e.Source == "/approval:finance" {
			t.Errorf("wire out of the folded approval: %s", e.ID)
		}
	}
}

// deadlineScripts are the scripts the review of PR 179 broke the first
// version with: deadlines kept in a name, shared or reassignable, and
// refusals with no literal to sit on. They are corpus and fuzz seeds.
var deadlineScripts = map[string]string{
	"const ttl": `const FRIST = ms("2d");
const ok = approve("f", { x: 1 }, { ttl: FRIST });
return { s: ok };`,
	"const signal timeout": `const F = ms("30d");
const z = signal("s", { timeout: F });
return { z: z };`,
	"const fork timeout": `const T = ms("10m");
const r = all([() => agent("anschreiben", { x: 1 })], { timeout: T });
return { n: r.length };`,
	"const default": `const FRIST = input.t ?? ms("2d");
const z = signal("s", { timeout: FRIST });
return { z: z };`,
	"shared const": `const FRIST = ms("2d");
const ok = approve("f", { x: 1 }, { ttl: FRIST });
const z = signal("s", { timeout: FRIST });
return { s: ok, z: z };`,
	"let deadline": `let F = ms("30d");
const z = signal("s", { timeout: F });
return { z: z };`,
	"and condition": `const k = agent("klassifizieren", { auftrag: input.auftrag });
if (when("x", k.betrag > 5 && k.kunde === "a")) { return { s: 1 }; }
return { s: 2 };`,
	"literal both sides": `if (when("x", 3 > 2)) { return { s: 1 }; }
return { s: 2 };`,
}

func TestBlueprintDeadlineScriptsHoldTheInvariants(t *testing.T) {
	for name, code := range deadlineScripts {
		t.Run(name, func(t *testing.T) {
			g := gen(t, code)
			bp, err := BlueprintOf(code, opts)
			if err != nil {
				t.Fatal(err)
			}
			if bad := blueprintInvariants(g, bp); len(bad) > 0 {
				t.Fatal(strings.Join(bad, "\n"))
			}
			if err := validateBlueprint(t, bp); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A deadline in a constant is the constant's field, bound to the node whose
// edit offers it, and the value stays visible.
func TestBlueprintConstDeadlineIsAField(t *testing.T) {
	for _, tc := range []struct{ script, node, op string }{
		{"const ttl", "/approval:f", "set_deadline"},
		{"const signal timeout", "/wait:signal s", "set_deadline"},
		{"const fork timeout", "/fork:1", "set_deadline"},
	} {
		bp, err := BlueprintOf(deadlineScripts[tc.script], opts)
		if err != nil {
			t.Fatal(err)
		}
		var cname string
		for _, n := range bp.Nodes {
			if n.Data.Kind == dataConst {
				cname = n.ID
			}
		}
		fs := fieldsOf(bp)
		if len(fs) != 1 || fs[0].node != cname || fs[0].pin != "v" || fs[0].f.Kind != "text" || fs[0].f.Readonly ||
			fs[0].bind.Op != tc.op || fs[0].bind.Node != tc.node || fs[0].f.Src == nil {
			t.Errorf("%s: fields = %+v (const node %q)", tc.script, fs, cname)
		}
		if f := fs[0].f.Initial; f != "2d" && f != "30d" && f != "10m" {
			t.Errorf("%s: initial %v", tc.script, f)
		}
		if n := bpNodeOf(t, bp, cname); n.pin("v").DataType != "duration" || n.pin("v:") == nil {
			t.Errorf("%s: const pins %+v", tc.script, n.Data.Pins)
		}
	}
}

// `const FRIST = input.t ?? ms("2d")`: the name stands for its default, so
// the field is on the `??` where the code has the value.
func TestBlueprintConstDefaultPutsTheFieldOnTheDefault(t *testing.T) {
	bp, err := BlueprintOf(deadlineScripts["const default"], opts)
	if err != nil {
		t.Fatal(err)
	}
	fs := fieldsOf(bp)
	if len(fs) != 1 || fs[0].node != "#/wait:signal s#timeout" || fs[0].pin != "a:1" || fs[0].f.Initial != "2d" || fs[0].f.Readonly || fs[0].bind.Node != "/wait:signal s" {
		t.Fatalf("fields = %+v", fs)
	}
	if !hasBPEdge(bp, "d:#input#v:t->#/wait:signal s#timeout#a:0") {
		t.Error("no wire from input.t")
	}
}

// A refusal never puts a field on a wired pin (Flowit hides it): a deadline
// constant two places share is one readonly field on the constant, and a
// reassignable one is said in the tooltip of the wired pin.
func TestBlueprintRefusedDeadlinesAreVisible(t *testing.T) {
	bp, err := BlueprintOf(deadlineScripts["shared const"], opts)
	if err != nil {
		t.Fatal(err)
	}
	fs := fieldsOf(bp)
	if len(fs) != 1 || fs[0].node != "#const:FRIST" || !fs[0].f.Readonly || fs[0].f.Hint == "" || fs[0].f.Initial != "2d" {
		t.Fatalf("shared: fields = %+v", fs)
	}
	bp, err = BlueprintOf(deadlineScripts["let deadline"], opts)
	if err != nil {
		t.Fatal(err)
	}
	if fs := fieldsOf(bp); len(fs) != 0 {
		t.Fatalf("reassignable: fields = %+v", fs)
	}
	p := bpNodeOf(t, bp, "/wait:signal s").pin("a:timeout")
	if !strings.Contains(p.Description, "Nicht änderbar: ") || !strings.Contains(p.Description, "F") {
		t.Errorf("tooltip = %q", p.Description)
	}
}

func TestBlueprintRefusalWithoutLiteralIsVisible(t *testing.T) {
	bp, err := BlueprintOf(deadlineScripts["and condition"], opts)
	if err != nil {
		t.Fatal(err)
	}
	if fs := fieldsOf(bp); len(fs) != 0 {
		t.Fatalf("fields = %+v", fs)
	}
	p := bpNodeOf(t, bp, "/branch:x").pin("a:cond")
	n := bpNodeOf(t, bp, "#/branch:x#cond")
	if !strings.Contains(p.Description, "Nicht änderbar: ") || !strings.Contains(n.Data.Description, "Nicht änderbar: ") {
		t.Errorf("pin %q, node %q", p.Description, n.Data.Description)
	}
	// Both sides literal: a readonly field, with the value the code has.
	bp, err = BlueprintOf(deadlineScripts["literal both sides"], opts)
	if err != nil {
		t.Fatal(err)
	}
	fs := fieldsOf(bp)
	if len(fs) != 1 || !fs[0].f.Readonly || fs[0].f.Initial != 3.0 || fs[0].f.Hint == "" {
		t.Fatalf("3 > 2: fields = %+v", fs)
	}
}

// The second comparison of a shared threshold constant is refused too, with
// the same reason; the one field is bound to the first and says both lines.
func TestBlueprintSharedThresholdSecondBranch(t *testing.T) {
	code := `
const LIMIT = 100;
const k = agent("klassifizieren", { auftrag: input.auftrag });
if (when("hoch", k.betrag > LIMIT)) { return { status: 1 }; }
if (when("tief", k.betrag < LIMIT)) { return { status: 2 }; }
return { status: 3 };`
	g := gen(t, code)
	var reasons []string
	for _, id := range []string{"/branch:hoch", "/branch:tief"} {
		e := node(t, g, id).Data[editsKey].(map[string]any)[editSetThreshold].(map[string]any)
		if e["blocked"] != BlockedSharedConstant || e["const"] != "LIMIT" {
			t.Errorf("%s: edit = %v", id, e)
		}
		reasons = append(reasons, e["reason"].(string))
	}
	bp, _ := BlueprintOf(code, opts)
	fs := fieldsOf(bp)
	if len(fs) != 1 || fs[0].bind.Node != "/branch:hoch" || fs[0].f.Hint != reasons[0] || reasons[0] != reasons[1] {
		t.Errorf("fields = %+v, reasons %q", fs, reasons)
	}
}

// A reader who may not edit gets what FlowJSON gives them: no field, bind or
// action, and no refusal text either (it would explain an offer nobody makes).
// The scripts are the ones that carry a refusal on a pin and on a node.
func TestBlueprintWithoutEditsDropsRefusalHints(t *testing.T) {
	for _, name := range []string{"and condition", "literal both sides", "let deadline"} {
		code := deadlineScripts[name]
		bp, err := BlueprintOf(code, opts)
		if err != nil {
			t.Fatal(err)
		}
		before := 0
		for _, n := range bp.Nodes {
			before += len(n.Data.Fields) + len(n.Data.Actions)
			if strings.Contains(n.Data.Description, bpNotEditable) {
				before++
			}
			for _, p := range n.Data.Pins {
				if strings.Contains(p.Description, bpNotEditable) {
					before++
				}
			}
		}
		if before == 0 {
			t.Fatalf("%s: the script offers or refuses nothing, the test proves nothing", name)
		}
		bp.WithoutEdits()
		for _, n := range bp.Nodes {
			d := n.Data
			if len(d.Fields)+len(d.Bind)+len(d.Actions) != 0 || strings.Contains(d.Description, bpNotEditable) {
				t.Errorf("%s: node %s still offers or refuses: %+v", name, n.ID, d)
			}
			for _, p := range d.Pins {
				if strings.Contains(p.Description, bpNotEditable) {
					t.Errorf("%s: pin %s.%s keeps %q", name, n.ID, p.ID, p.Description)
				}
			}
		}
	}
}

// ---- frames, written out by hand ----

// The lead example's frames and their members, from workflow.js: four stages,
// in the order of the code; the agent before the first stage and the input
// belong to none; LIMIT and text are read in one stage each, so they sit in
// it.
func TestBlueprintFramesLead(t *testing.T) {
	bp := leadBlueprint(t)
	var frames []string
	members := map[string][]string{}
	types := map[string]string{}
	for i, n := range bp.Nodes {
		types[n.ID] = n.Type
		if n.Type == FrameType {
			if i != len(frames) {
				t.Errorf("frame %s at %d, not before the other nodes", n.ID, i)
			}
			frames = append(frames, n.ID+"="+n.Data.Title)
			continue
		}
		members[n.ParentID] = append(members[n.ParentID], n.ID)
	}
	if want := []string{"prüfung/frame=prüfung", "rechnung/frame=rechnung", "versand/frame=versand", "zahlung/frame=zahlung"}; !slices.Equal(frames, want) {
		t.Fatalf("frames %v, want %v", frames, want)
	}
	want := map[string][]string{
		"": {"/agent:klassifizieren", "#input"},
		"prüfung/frame": {"prüfung/stage:prüfung", "prüfung/branch:über Limit", "prüfung/approval:finance", "prüfung/end:1",
			"#prüfung/branch:über Limit#cond", "#const:LIMIT"},
		"rechnung/frame": {"rechnung/stage:rechnung", "rechnung/code:createInvoice", "rechnung/fork:1", "rechnung/agent:anschreiben", "rechnung/join:1"},
		"versand/frame":  {"versand/stage:versand", "versand/effect:notify", "#versand/effect:notify#1", "#var:text"},
		"zahlung/frame": {"zahlung/stage:zahlung", "zahlung/wait:signal zahlungseingang", "zahlung/branch:bezahlt", "zahlung/end:1",
			"zahlung/effect:notify", "zahlung/end:2", "#zahlung/wait:signal zahlungseingang#timeout", "#zahlung/effect:notify#1", "#zahlung/effect:notify#2"},
	}
	for parent, ids := range want {
		if got := members[parent]; !slices.Equal(got, ids) {
			t.Errorf("members of %q:\n got %v\nwant %v", parent, got, ids)
		}
	}
	for parent := range members {
		if parent != "" && types[parent] != FrameType {
			t.Errorf("parentId %q names no frame", parent)
		}
	}
}

// A value read in two stages belongs to neither: in one frame it would pull
// the other stage's wire across the frame. What one stage alone reads (the
// comparisons) stays in it.
func TestBlueprintFramesSharedValue(t *testing.T) {
	code := `
const LIMIT = 100;
let text = "hallo";
const k = agent("klassifizieren", { auftrag: input.auftrag });
stage("a");
if (when("groß", k.betrag > LIMIT)) {
  notify("x", "groß", text);
}
stage("b");
if (when("klein", k.betrag < LIMIT)) {
  notify("x", "klein", text);
}
`
	bp, err := BlueprintOf(code, opts)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	frames := 0
	for _, n := range bp.Nodes {
		if n.Type == FrameType {
			frames++
		}
		if strings.HasPrefix(n.ID, "#") {
			got[n.ID] = n.ParentID
		}
	}
	if frames != 2 {
		t.Errorf("%d frames, want 2", frames)
	}
	for id, want := range map[string]string{"#const:LIMIT": "", "#var:text": "", "#input": "",
		"#a/branch:groß#cond": "a/frame", "#b/branch:klein#cond": "b/frame"} {
		if p, ok := got[id]; !ok || p != want {
			t.Errorf("%s: parentId %q (present %v), want %q; all: %v", id, p, ok, want, got)
		}
	}
}

// A stage name that comes back has one frame holding both parts (ADR-0038,
// revision 2026-12-20).
func TestBlueprintFramesRepeatedStage(t *testing.T) {
	code := `
stage("a");
notify("x", "eins", "1");
stage("b");
notify("x", "zwei", "2");
stage("a");
notify("x", "drei", "3");
`
	bp, err := BlueprintOf(code, opts)
	if err != nil {
		t.Fatal(err)
	}
	frames := map[string]bool{}
	members := map[string]int{}
	for _, n := range bp.Nodes {
		if n.Type == FrameType {
			frames[n.ID] = true
			continue
		}
		if n.Data.Stage != "" {
			members[n.ParentID]++
			if n.ParentID != FrameID(n.Data.Stage) {
				t.Errorf("%s: parentId %q, want %q", n.ID, n.ParentID, FrameID(n.Data.Stage))
			}
		}
	}
	if len(frames) != 2 || !frames["a/frame"] || !frames["b/frame"] {
		t.Errorf("frames %v, want a/frame and b/frame", frames)
	}
	if members["a/frame"] <= members["b/frame"] {
		t.Errorf("members %v: both parts of a belong to a/frame", members)
	}
}

// A frame serializes as Flowit's comment data and nothing else; a blueprint
// node keeps every key it had.
func TestBlueprintFrameJSON(t *testing.T) {
	raw, err := json.Marshal(leadBlueprint(t))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Nodes []map[string]json.RawMessage `json:"nodes"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if got := string(doc.Nodes[0]["data"]); got != `{"title":"prüfung","color":"blue"}` {
		t.Errorf("frame data %s", got)
	}
	if string(doc.Nodes[0]["zIndex"]) != "-1" || len(doc.Nodes[0]) != 5 {
		t.Errorf("frame keys %v", doc.Nodes[0])
	}
	var stage map[string]json.RawMessage
	for _, n := range doc.Nodes {
		if string(n["id"]) == `"prüfung/stage:prüfung"` {
			stage = n
		}
	}
	var d map[string]any
	_ = json.Unmarshal(stage["data"], &d)
	if _, ok := d["pins"]; !ok || d["kind"] != "stage" || string(stage["parentId"]) != `"prüfung/frame"` {
		t.Errorf("stage node %v", stage)
	}
}
