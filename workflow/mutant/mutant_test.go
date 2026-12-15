package mutant

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/scriptcheck"
)

var update = flag.Bool("update", false, "rewrite the golden file")

func example(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../examples/rechnungsfreigabe/workflow.js")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func list(ms []Mutant) string {
	var b strings.Builder
	for _, m := range ms {
		fmt.Fprintf(&b, "%s\t%s\tZeile %d\t%s\n", m.ID, m.Kind, m.Line, m.Label)
	}
	return b.String()
}

func TestGenerate_GoldenOnTheExample(t *testing.T) {
	got := list(Generate(example(t), []string{"notify"}))
	golden := filepath.Join("testdata", "example.golden.txt")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("mutants moved; rerun with -update and read the diff:\n%s", got)
	}
}

func TestGenerate_IsDeterministicAndOrdered(t *testing.T) {
	a := Generate(example(t), []string{"notify"})
	b := Generate(example(t), []string{"notify"})
	if list(a) != list(b) {
		t.Fatal("two calls gave different lists")
	}
	for i := 1; i < len(a); i++ {
		if a[i].Line < a[i-1].Line {
			t.Errorf("%s (line %d) comes after %s (line %d)", a[i].ID, a[i].Line, a[i-1].ID, a[i-1].Line)
		}
	}
}

// Each mutant is the original with exactly one span replaced, including a
// span behind a multi-byte letter: an offset counted in characters would cut
// the umlaut in two.
func TestGenerate_SplicesTheRightSpan(t *testing.T) {
	code := example(t)
	for _, m := range Generate(code, []string{"notify"}) {
		if m.Code == code {
			t.Errorf("%s is the original", m.ID)
		}
		if err := scriptcheck.CheckWorkflow(m.Code, map[string]bool{"klassifizieren": true, "anschreiben": true}); err != nil {
			t.Errorf("%s (%s) does not pass the workflow check: %v", m.ID, m.Label, err)
		}
	}
	for _, m := range Generate(code, []string{"notify"}) {
		if m.Kind == Boundary && !strings.Contains(m.Code, "k.betrag >= LIMIT") {
			t.Errorf("boundary mutant lacks >=: %s", m.Code)
		}
		if m.Kind == ApproveTrue && !strings.Contains(m.Code, "const ok = true;") {
			t.Errorf("approve mutant is not `const ok = true;`")
		}
		if m.Kind == WhenNegate && m.Label == "Bedingung von 'bezahlt' umgekehrt" && !strings.Contains(m.Code, "when(\"bezahlt\", !(zahlung))") {
			t.Errorf("when-negate wrong: %s", m.Code)
		}
	}
}

func TestGenerate_BoundaryFlipsEachComparison(t *testing.T) {
	code := `const k = agent("a", {});
if (when("zone", k.x >= 1 && k.y < 2 || k.z <= 3)) { return 1; }
return 2;`
	var got []string
	for _, m := range Generate(code, nil) {
		if m.Kind == Boundary {
			got = append(got, m.Label)
		}
	}
	want := []string{"Grenze von 'zone' (>= statt >)", "Grenze von 'zone' (< statt <=)", "Grenze von 'zone' (<= statt <)"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("boundary labels = %q, want %q", got, want)
	}
}

// A decision inside an all() thunk is a place the workflow check allows only
// for a call that waits; turning it into a constant leaves a thunk the check
// refuses, and a mutant the check refuses is not a counter-test.
func TestGenerate_MutantInsideThunkIsRefusedByTheCheck(t *testing.T) {
	code := `const r = all([() => approve("finance", {})], { timeout: ms("1m") });
return r;`
	ms := Generate(code, nil)
	if len(ms) != 1 || ms[0].Kind != ApproveTrue {
		t.Fatalf("mutants = %q", list(ms))
	}
	if err := scriptcheck.CheckWorkflow(ms[0].Code, map[string]bool{"a": true}); err == nil {
		t.Errorf("the workflow check accepts %q; this test pins that an all() thunk with no waiting call is refused", ms[0].Code)
	}
}

func TestCap_RoundRobinByKind(t *testing.T) {
	var ms []Mutant
	for i := 0; i < 10; i++ {
		ms = append(ms, Mutant{ID: fmt.Sprintf("B%d", i), Kind: Boundary})
	}
	ms = append(ms, Mutant{ID: "A", Kind: ApproveTrue}, Mutant{ID: "D", Kind: DropEffect})
	got, capped := Cap(ms, 4)
	if !capped || len(got) != 4 {
		t.Fatalf("got %d capped=%v", len(got), capped)
	}
	ids := ""
	for _, m := range got {
		ids += m.ID + " "
	}
	if ids != "B0 B1 A D " {
		t.Errorf("kept %q, want one of each kind first", ids)
	}
	if all, capped := Cap(ms, 99); capped || len(all) != len(ms) {
		t.Errorf("under the cap nothing is dropped")
	}
}

func TestGenerate_NoParseNoMutants(t *testing.T) {
	if ms := Generate("const = ;", nil); len(ms) != 0 {
		t.Errorf("mutants of broken code: %v", ms)
	}
}

// A condition that ends on, or whose left side ends on, a name goja
// mis-measures (non-ASCII, optional chain) is cut at its real end: the
// mutant is the original with exactly the condition negated or the operator
// flipped.
func TestGenerate_ConditionsEndingOnNonASCIINames(t *testing.T) {
	for _, c := range []struct{ cond, negated, flipped string }{
		{"1 < k.größe", "!(1 < k.größe)", "1 <= k.größe"},
		{"1 < k?.größe", "!(1 < k?.größe)", "1 <= k?.größe"},
		{"k.größe > 1", "!(k.größe > 1)", "k.größe >= 1"},
		{"k?.größe > 1", "!(k?.größe > 1)", "k?.größe >= 1"},
		{"k.好好好 > 1", "!(k.好好好 > 1)", "k.好好好 >= 1"},
	} {
		code := "stage(\"s\");\nconst k = agent(\"a\", {});\nif (when(\"w\", " + c.cond + ")) return 1;\nreturn 2;\n"
		want := map[string]string{
			WhenNegate: strings.Replace(code, c.cond, c.negated, 1),
			Boundary:   strings.Replace(code, c.cond, c.flipped, 1),
		}
		got := map[string]string{}
		for _, m := range Generate(code, nil) {
			got[m.Kind] = m.Code
		}
		for kind, w := range want {
			if got[kind] != w {
				t.Errorf("%s of %q:\n got %q\nwant %q", kind, c.cond, got[kind], w)
			}
		}
	}
}
