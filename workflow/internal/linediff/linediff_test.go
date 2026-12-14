package linediff

import (
	"strings"
	"testing"
)

func TestUnified(t *testing.T) {
	a := "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\n"
	b := "a\nb\nc\nd\nX\nf\ng\nh\ni\nj\n"
	want := "@@ -2,7 +2,7 @@\n b\n c\n d\n-e\n+X\n f\n g\n h\n"
	if got := Unified(a, b, 3); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func TestEqualAndEmpty(t *testing.T) {
	if got := Unified("x\n", "x\n", 3); got != "" {
		t.Errorf("equal texts: %q", got)
	}
	if got := Unified("", "a\nb\n", 3); got != "@@ -0,0 +1,2 @@\n+a\n+b\n" {
		t.Errorf("from empty: %q", got)
	}
	if got := Unified("a\n", "", 3); got != "@@ -1 +0,0 @@\n-a\n" {
		t.Errorf("to empty: %q", got)
	}
}

func TestInsertedBlockKeepsTheRestAligned(t *testing.T) {
	a := "if (x) {\n  y();\n}\nreturn 1;\n"
	b := "if (x) {\n  y();\n}\nif (z) {\n  w();\n}\nreturn 1;\n"
	got := Unified(a, b, 1)
	if strings.Count(got, "\n+") != 3 || strings.Contains(got, "\n-") {
		t.Fatalf("an insertion shows as %s", got)
	}
}

func TestFarChangesAreTwoHunks(t *testing.T) {
	var a, b []string
	for i := 0; i < 30; i++ {
		a = append(a, "l")
		b = append(b, "l")
	}
	a[2], b[2] = "old1", "new1"
	a[27], b[27] = "old2", "new2"
	got := Unified(strings.Join(a, "\n")+"\n", strings.Join(b, "\n")+"\n", 2)
	if strings.Count(got, "@@ -") != 2 {
		t.Fatalf("want two hunks:\n%s", got)
	}
}

// A text too big for the table still gets a true diff.
func TestBeyondTheTableIsWholeReplacement(t *testing.T) {
	var a, b strings.Builder
	for i := 0; i < 2500; i++ {
		a.WriteString("a" + string(rune('A'+i%26)) + "\n")
		b.WriteString("b" + string(rune('A'+i%26)) + "\n")
	}
	got := Unified(a.String(), b.String(), 0)
	if strings.Count(got, "\n-") != 2500 || strings.Count(got, "\n+") != 2500 {
		t.Fatalf("diff has %d removals", strings.Count(got, "\n-"))
	}
}
