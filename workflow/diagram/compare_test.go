package diagram

import "testing"

func TestCompare(t *testing.T) {
	base := gen(t, "stage(\"a\");\nif (when(\"groß\", input.n > 10)) return 2;\nstage(\"b\");\nreturn 1;\n")
	draft := gen(t, "stage(\"a\");\nif (when(\"sehr groß\", input.n > 10)) return 2;\nstage(\"b\");\nstage(\"c\");\nreturn 1;\n")
	c := Compare(base, draft)
	// A branch's id carries its label, so renaming one is a box removed and
	// one added; Relabeled is for a box whose id survives (below).
	if len(c.Added) != 3 || c.Added[1].Label != "c" {
		t.Errorf("added = %+v", c.Added)
	}
	if len(c.Removed) != 2 || c.Removed[0].Label != "groß" {
		t.Errorf("removed = %+v", c.Removed)
	}
	back := Compare(draft, base)
	if len(back.Removed) != 3 || len(back.Added) != 2 {
		t.Errorf("reverse = %+v", back)
	}
	if same := Compare(base, base); len(same.Added)+len(same.Removed)+len(same.Relabeled) != 0 || same.Added == nil {
		t.Errorf("same graph = %+v", same)
	}
	if fresh := Compare(nil, base); len(fresh.Added) != len(base.Nodes) || fresh.Removed == nil {
		t.Errorf("no base = %+v", fresh)
	}

	// A box whose id survives under another label is renamed. The generator
	// keeps ids stable when only wording changes, so it is built by hand here.
	node := func(label string) *Graph {
		return &Graph{Nodes: []*Node{{ID: "a/stage:a", Type: "stage", Data: map[string]any{"label": label}}}}
	}
	r := Compare(node("alt"), node("neu"))
	if len(r.Relabeled) != 1 || r.Relabeled[0].Was != "alt" || r.Relabeled[0].Now != "neu" || len(r.Added)+len(r.Removed) != 0 {
		t.Errorf("relabeled = %+v", r)
	}
}
