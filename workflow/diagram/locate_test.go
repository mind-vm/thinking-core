package diagram

import (
	"testing"

	"github.com/mind-vm/goja"
)

func TestLocateAnchorsAndBoxes(t *testing.T) {
	code := lead(t)
	g := gen(t, code)
	cases := []struct {
		needle string
		want   string
	}{
		{`agent("klassifizieren"`, "/agent:klassifizieren"},
		{`approve("finance"`, "prüfung/approval:finance"},
		{`createInvoice(k)`, "rechnung/code:createInvoice"},
		{`all([`, "rechnung/fork:1"},
		{`agent("anschreiben"`, "rechnung/agent:anschreiben"},
		{`notify(k.email, "Rechnung "`, "versand/effect:notify"},
		{`signal("zahlungseingang"`, "zahlung/wait:signal zahlungseingang"},
		{`notify(k.email, "Zahlungserinnerung`, "zahlung/effect:notify"},
	}
	for _, c := range cases {
		got, ok := g.Locate([]Pos{posOf(t, code, c.needle)})
		if !ok || got != c.want {
			t.Errorf("%s: Locate = %q, %v; want %q", c.needle, got, ok, c.want)
		}
	}
	// ms() inside the signal call is not an anchor, it is inside the wait box.
	if got, ok := g.Locate([]Pos{posOf(t, code, `ms("30d")`)}); !ok || got != "zahlung/wait:signal zahlungseingang" {
		t.Errorf("inside the wait box: %q %v", got, ok)
	}
}

func TestLocateHelperResolvesToTheCallSite(t *testing.T) {
	code := "function helper() { return createInvoice(1); }\nconst r = helper();\nnotify(r);"
	g := gen(t, code)
	inner := posOf(t, code, "createInvoice(")
	outer := posOf(t, code, "helper();")
	if _, ok := g.Locate([]Pos{inner}); ok {
		t.Error("the helper body alone says nothing about where the call is")
	}
	got, ok := g.Locate([]Pos{inner, outer})
	if !ok || got != "/code:1" {
		t.Errorf("helper: %q %v", got, ok)
	}
}

func TestLocateUnmapped(t *testing.T) {
	g := gen(t, "notify(1);")
	for _, p := range []Pos{{99, 1}, {0, 0}} {
		if id, ok := g.Locate([]Pos{p}); ok {
			t.Errorf("%v mapped to %s", p, id)
		}
	}
	if _, ok := g.Locate(nil); ok {
		t.Error("no sites")
	}
}

func TestLocateInsideThunkArguments(t *testing.T) {
	code := `all([() => agent("anschreiben", { x: f(1) })]);`
	g := gen(t, code)
	if id, ok := g.Locate([]Pos{posOf(t, code, "f(1)")}); !ok || id != "/agent:anschreiben" {
		t.Errorf("argument of a thunk call: %q %v", id, ok)
	}
}

// Columns count bytes, 1-based, exactly as the goja runtime reports a call.
// This runs a script with text outside ASCII before the calls on the same
// line and holds the generator's positions against the runtime's own, so a
// change in how either counts shows up here and not as a node that is quietly
// never found.
func TestPositionsAgreeWithTheRuntime(t *testing.T) {
	code := "const s = 'äö€'; const k = agent(\"klassifizieren\", {}); notify(s);\n" +
		"const ü = createInvoice(k);"
	g := gen(t, code)

	vm := goja.New()
	var sites []Pos
	record := func(name string) {
		_ = vm.Set(name, func(goja.FunctionCall) goja.Value {
			// Frame 0 is this native function, frame 1 the script call.
			f := vm.CaptureCallStack(0, nil)[1].Position()
			sites = append(sites, Pos{Line: f.Line - 1, Col: f.Column})
			return goja.Undefined()
		})
	}
	for _, n := range []string{"agent", "notify", "createInvoice"} {
		record(n)
	}
	// The wrapper adds one line, as the sandbox's does.
	if _, err := vm.RunString("(function(){\n" + code + "\n})()"); err != nil {
		t.Fatal(err)
	}
	want := []string{"/agent:klassifizieren", "/effect:notify", "/code:createInvoice"}
	if len(sites) != len(want) {
		t.Fatalf("sites %v", sites)
	}
	for i, s := range sites {
		if s != posOf(t, code, []string{"agent(", "notify(", "createInvoice("}[i]) {
			t.Errorf("runtime %v disagrees with byte offsets", s)
		}
		if id, ok := g.Locate([]Pos{s}); !ok || id != want[i] {
			t.Errorf("runtime site %v located %q %v, want %s", s, id, ok, want[i])
		}
	}
	// "const s = 'äö€'; const k = " is 31 bytes (but 25 characters) long.
	if src := node(t, g, "/agent:klassifizieren").Data["src"].(Src); src.Line != 1 || src.Col != 32 {
		t.Errorf("src column %+v counts characters, not bytes", src)
	}
}

// The lead example run for real against stand-ins for its builtins: every
// gated call the run makes lands on the node a reader would expect.
func TestLeadExampleRunLocatesEveryCall(t *testing.T) {
	code := lead(t)
	g := gen(t, code)
	vm := goja.New()
	var got []string
	gated := func(name string, ret func(goja.FunctionCall) goja.Value) {
		_ = vm.Set(name, func(c goja.FunctionCall) goja.Value {
			f := vm.CaptureCallStack(0, nil)[1].Position()
			id, ok := g.Locate([]Pos{{f.Line - 1, f.Column}})
			if !ok {
				t.Errorf("%s at %v not located", name, f)
			}
			got = append(got, id)
			return ret(c)
		})
	}
	val := func(js string) func(goja.FunctionCall) goja.Value {
		return func(goja.FunctionCall) goja.Value { v, _ := vm.RunString("(" + js + ")"); return v }
	}
	gated("agent", func(c goja.FunctionCall) goja.Value {
		v, _ := vm.RunString(`({kunde:"k",betrag:20000,email:"a@b",text:"hi"})`)
		return v
	})
	gated("approve", val("true"))
	gated("createInvoice", val(`({id:"r1"})`))
	gated("notify", val("null"))
	gated("signal", val("null"))
	// correlate() has no node: the run's own bookkeeping, not a step.
	_ = vm.Set("correlate", func(goja.FunctionCall) goja.Value { return goja.Undefined() })
	gated("all", func(c goja.FunctionCall) goja.Value {
		call, _ := goja.AssertFunction(c.Argument(0).ToObject(vm).Get("0"))
		r, err := call(goja.Undefined())
		if err != nil {
			panic(err)
		}
		return vm.NewArray(r)
	})
	_ = vm.Set("stage", func(goja.FunctionCall) goja.Value { return goja.Undefined() })
	_ = vm.Set("when", func(c goja.FunctionCall) goja.Value { return c.Argument(1) })
	_ = vm.Set("ms", func(goja.FunctionCall) goja.Value { return vm.ToValue(1) })
	_ = vm.Set("input", vm.NewObject())
	if _, err := vm.RunString("(function(){\n" + code + "\n})()"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"/agent:klassifizieren", "prüfung/approval:finance", "rechnung/code:createInvoice",
		"rechnung/fork:1", "rechnung/agent:anschreiben", "versand/effect:notify",
		"zahlung/wait:signal zahlungseingang", "zahlung/effect:notify",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("call %d located at %s, want %s", i, got[i], want[i])
		}
	}
}
