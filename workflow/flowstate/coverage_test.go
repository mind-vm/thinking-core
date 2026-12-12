package flowstate

import (
	"testing"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

const coverageCode = `const a = foo(1);
for (const x of [1, 2, 3]) {
  bar(x);
}
if (when("zweig", a > 1)) {
  baz(a);
}
`

func calls(t *testing.T, names ...string) []scenario.CallEntry {
	t.Helper()
	var out []scenario.CallEntry
	for i, n := range names {
		s := site(t, coverageCode, n+"(")
		out = append(out, scenario.CallEntry{Seq: 1, Index: i, Name: n, Verdict: "allow", Line: s[0], Col: s[1], Sites: [][2]int{s}})
	}
	return out
}

// A node's badge is the number of runs that reached it, not of the calls made
// there: bar runs three times in each of the two runs, and is reached by two.
func TestCoverageCountsRunsNotCalls(t *testing.T) {
	g := generate(t, coverageCode)
	loop := calls(t, "foo", "bar")
	loop = append(loop, loop[1], loop[1])
	loop[2].Index, loop[3].Index = 2, 3
	runs := []scenario.Result{
		{Calls: loop},
		{Calls: loop},
		{Calls: calls(t, "foo", "bar", "baz")},
	}
	st := Coverage(g, runs, []string{"a", "a", "b"})
	bar := st.Nodes["/code:bar"]
	if bar.Status != StatusDone || bar.Badge != "3×" {
		t.Errorf("bar = %+v, want done 3×", bar)
	}
	baz := st.Nodes["/code:baz"]
	if baz.Status != StatusDone || baz.Badge != "1×" || baz.Message != "b" {
		t.Errorf("baz = %+v, want done 1× b", baz)
	}
	if foo := st.Nodes["/code:foo"]; foo.Message != "a, b" {
		t.Errorf("foo message = %q, want the distinct names in order", foo.Message)
	}
}

// A node no run reached is skipped, never idle: idle would clear a status in
// Flowit instead of showing the gap. Calls of a child agent name nothing on
// this diagram and do not count.
func TestCoverageSkipsWhatNoRunReaches(t *testing.T) {
	g := generate(t, coverageCode)
	cs := calls(t, "foo", "bar")
	child := calls(t, "baz")[0]
	child.Agent, child.Index = "kind", 9
	st := Coverage(g, []scenario.Result{{Calls: append(cs, child)}}, []string{"a"})
	if n := st.Nodes["/code:baz"]; n.Status != StatusSkipped || n.Badge != "" {
		t.Errorf("baz = %+v, want skipped", n)
	}
	for id, n := range st.Nodes {
		if n.Status == StatusIdle {
			t.Errorf("node %s is idle", id)
		}
	}
	for id, s := range st.Edges {
		if s != EdgeDone {
			t.Errorf("edge %s = %s", id, s)
		}
	}
}

func TestCoverageClipsNames(t *testing.T) {
	g := generate(t, coverageCode)
	cs := calls(t, "foo")
	runs := []scenario.Result{{Calls: cs}, {Calls: cs}, {Calls: cs}, {Calls: cs}}
	st := Coverage(g, runs, []string{"a", "b", "c", "d"})
	if got := st.Nodes["/code:foo"].Message; got != "a, b, c, …" {
		t.Errorf("message = %q", got)
	}
}
