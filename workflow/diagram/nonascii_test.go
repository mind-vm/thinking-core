package diagram

import (
	"strings"
	"testing"
)

// nonASCIISeeds are scripts whose last token before a boundary is a name goja
// mis-measures: non-ASCII (UTF-16 behind a marker) or escaped. Each fuzzer
// starts from them.
var nonASCIISeeds = []string{
	"return A000ݥ",
	"stage(\"a\");\nconst A000ݥ = 1;\nreturn A000ݥ",
	"stage(\"a\");\nconst k = agent(\"klassifizieren\", {});\nconst größe = k.betrag;\nconst 好好好 = 好;\nnotify(größe + 好好好)",
	"stage(\"a\");\nconst \\u0061b = 1;\nconst x = \\u0061b;\nreturn x",
	"stage(\"a\");\nconst k = agent(\"klassifizieren\", {});\nif (when(\"a\", 1 < k?.größe)) return k?.A000ݥ;\nreturn new Fehler()",
	"stage(\"a\");\nclass A { #ab = 1; m() { return this.#ab; } }\nreturn new A()",
	"stage(\"a\");\nreturn [...k?.größe, ...好好好]",
}

// The crasher, literally: the parser put the end of the identifier past the
// source, and slicing the source by it panicked.
func TestNonASCIIIdentifierEndDoesNotPanic(t *testing.T) {
	for _, code := range []string{"return A000ݥ", "return A000ݥ;", "A000ݥ", "x = ݥ"} {
		g, err := Generate(code, Options{})
		if err != nil && strings.Contains(err.Error(), "internal error") {
			t.Errorf("%q: %v", code, err)
		}
		_ = g
	}
	for _, code := range nonASCIISeeds {
		if _, err := Generate(code, opts); err != nil && strings.Contains(err.Error(), "internal error") {
			t.Errorf("%q: %v", code, err)
		}
	}
}

// add_approval splices at the end of the rejection branch, so the end of a
// `return X;` must be the real one for every X that ends on a name goja
// mis-measures. A wrong end still parses and Apply accepts it, so the exact
// resulting source is the test.
func TestAddApprovalAfterBranchEndingOnAName(t *testing.T) {
	for _, ret := range []string{
		"return 好好好好好;", "return abcdef;", "return x?.abcdef;", "return x?.A000ݥ;", "return new Fehler();",
		"return a.größe;", "return [...größe];", "return f(...好好好好好);",
	} {
		code := "stage(\"s\");\nconst ok = approve(\"finance\", {}, { ttl: ms(\"1d\") });\nif (when(\"nein\", !ok)) " + ret + "\nnotify(1);\n"
		a, err := Apply(code, opts, []Edit{{Op: OpAddApproval, Node: "s/approval:finance", Position: "after", Role: "controlling", TTL: "2d", OnReject: raw("null")}}, limits)
		if err != nil {
			t.Errorf("%s: %v", ret, err)
			continue
		}
		wantCode(t, a.Code, "stage(\"s\");\nconst ok = approve(\"finance\", {}, { ttl: ms(\"1d\") });\nif (when(\"nein\", !ok)) "+ret+"\n"+
			"const freigabe_controlling = approve(\"controlling\", null, { ttl: ms(\"2d\") });\n"+
			"if (when(\"nicht freigegeben durch controlling\", !freigabe_controlling)) return null;\n"+
			"notify(1);\n")
	}
}

// A span that ends on a name ends at that name's last byte, counted in bytes
// like every other column.
func TestSrcEndsOnANonASCIIName(t *testing.T) {
	code := "stage(\"s\");\nconst k = agent(\"klassifizieren\", {});\nreturn k.größe;\n"
	g, err := Generate(code, opts)
	if err != nil {
		t.Fatal(err)
	}
	want := Src{Line: 3, Col: 1, EndLine: 3, EndCol: 1 + len("return k.größe")}
	for _, n := range g.Nodes {
		if n.ID == "s/end:1" {
			if n.Data["src"] != want {
				t.Errorf("src %+v, want %+v", n.Data["src"], want)
			}
			return
		}
	}
	t.Error("no end node")
}
