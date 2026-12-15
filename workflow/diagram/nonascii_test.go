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

// Apply splices by byte offsets; a name before the edit site must not move
// them, whether the name is non-ASCII (two to four bytes, a different count
// in goja's UTF-16) or escaped (six bytes spelling one character).
func TestApplyAfterNonASCIIIdentifiers(t *testing.T) {
	for _, pre := range []string{
		"const A000ݥ = 1;\n",
		"const größe = 2; const 好好好 = 3;\n",
		"const \\u0061b = 1; const c = \\u0061b;\nconst d = c\n",
		"const x = 好好好\n",
	} {
		// Inline literal in the comparison.
		code := pre + kAgent + "if (when(\"a\", k.x > 7.5)) return 1;\n"
		a := apply(t, code, limits, Edit{Op: OpSetThreshold, Node: "/branch:a", Value: raw("12")})
		wantCode(t, a.Code, replaceOnce(t, code, "k.x > 7.5", "k.x > 12"))

		// Through a named constant declared after the names.
		code = pre + "const LIMIT = 10000;\n" + kAgent + "if (when(\"a\", k.x > LIMIT)) return 1;\n"
		a = apply(t, code, limits, Edit{Op: OpSetThreshold, Node: "/branch:a", Value: raw("15000")})
		wantCode(t, a.Code, replaceOnce(t, code, "const LIMIT = 10000;", "const LIMIT = 15000;"))
	}
}

// A node's source span is in bytes: after a line with non-ASCII names the
// columns, and the end of a span that finishes on such a name, stay exact.
func TestSrcAfterNonASCIIName(t *testing.T) {
	line2 := "const größe = 1; notify(größe);"
	line4 := "if (when(\"a\", k.x > größe)) return 1;"
	code := "stage(\"s\");\n" + line2 + "\n" + kAgent + line4 + "\n"
	g, err := Generate(code, opts)
	if err != nil {
		t.Fatal(err)
	}
	col := func(line, sub string) int { return strings.Index(line, sub) + 1 }
	want := map[string]Src{
		"s/effect:notify": {Line: 2, Col: col(line2, "notify"), EndLine: 2, EndCol: col(line2, "notify") + len("notify(größe)")},
		"s/branch:a":      {Line: 4, Col: 1, EndLine: 4, EndCol: col(line4, "größe)") + len("größe)")},
	}
	for id, w := range want {
		var got any
		for _, n := range g.Nodes {
			if n.ID == id {
				got = n.Data["src"]
			}
		}
		if got != w {
			t.Errorf("%s: src %+v, want %+v", id, got, w)
		}
	}
}

// An insertion after a rejection branch that ends on a non-ASCII name: the
// end of the `if` is the splice point, and it must be the real end.
func TestAddApprovalAfterBranchEndingOnNonASCIIName(t *testing.T) {
	code := "stage(\"s\");\nconst größe = 好好好 + 1;\nconst ok = approve(\"finance\", {}, { ttl: ms(\"1d\") });\nif (when(\"nein\", !ok)) return größe;\nnotify(1);\n"
	a := apply(t, code, limits, Edit{Op: OpAddApproval, Node: "s/approval:finance", Position: "after", Role: "controlling", TTL: "2d", OnReject: raw("null")})
	wantCode(t, a.Code, "stage(\"s\");\nconst größe = 好好好 + 1;\nconst ok = approve(\"finance\", {}, { ttl: ms(\"1d\") });\nif (when(\"nein\", !ok)) return größe;\n"+
		"const freigabe_controlling = approve(\"controlling\", null, { ttl: ms(\"2d\") });\n"+
		"if (when(\"nicht freigegeben durch controlling\", !freigabe_controlling)) return null;\n"+
		"notify(1);\n")
}
