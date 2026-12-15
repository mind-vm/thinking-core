package diagram

import (
	"strings"
	"testing"
)

// The picture is the customer's only view of an edit, so a changed value must
// change it; literal expectations, so a regenerated golden cannot hide a
// missing line.
func TestMermaidShowsEditableValues(t *testing.T) {
	m := gen(t, lead(t)).Mermaid()
	for _, want := range []string{
		`{"über Limit<br/>#gt; 10 000"}`,
		`{{"Freigabe durch finance<br/>Frist 2d"}}`,
		`(("Parallel (alle)<br/>Frist 10m"))`,
		`(["wartet auf Signal „zahlungseingang“<br/>Frist 30d (Standard)"])`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("mermaid lacks %s:\n%s", want, m)
		}
	}
}

func TestMermaidChangesOnlyTheEditedNodesLine(t *testing.T) {
	code := lead(t)
	before := strings.Split(gen(t, code).Mermaid(), "\n")
	a := apply(t, code, limits, Edit{Op: OpSetDeadline, Node: "zahlung/wait:signal zahlungseingang", Value: raw(`"45d"`)})
	after := strings.Split(gen(t, a.Code).Mermaid(), "\n")
	if len(before) != len(after) {
		t.Fatalf("line count moved: %d -> %d", len(before), len(after))
	}
	var changed []string
	for i := range before {
		if before[i] != after[i] {
			changed = append(changed, before[i]+" => "+after[i])
		}
	}
	want := `    n14(["wartet auf Signal „zahlungseingang“<br/>Frist 30d (Standard)"]) => ` +
		`    n14(["wartet auf Signal „zahlungseingang“<br/>Frist 45d (Standard)"])`
	if len(changed) != 1 || changed[0] != want {
		t.Errorf("changed lines: %q", changed)
	}
}

func TestMermaidValueLineIsAbsentWhenBlocked(t *testing.T) {
	n := &Node{Data: map[string]any{editsKey: map[string]any{
		editSetThreshold: map[string]any{"value": float64(10), "op": ">", "blocked": BlockedSharedConstant},
		editSetDeadline:  map[string]any{"value": "2d", "blocked": BlockedLiteralForm},
	}}}
	if v := mermaidValue(n); v != "" {
		t.Errorf("blocked edits show %q", v)
	}
}

func TestGroupDigits(t *testing.T) {
	for in, want := range map[string]string{"5": "5", "1000": "1 000", "10000": "10 000", "1234567.5": "1 234 567.5", "-1000": "-1 000", "100": "100"} {
		if got := groupDigits(in); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}
