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

// callsIn makes the report entries of the calls whose "(" follows the given
// needles, in order, as the simulator would report them.
func callsIn(t *testing.T, code string, needles ...string) []scenario.CallEntry {
	t.Helper()
	var out []scenario.CallEntry
	for i, n := range needles {
		s := site(t, code, n)
		out = append(out, scenario.CallEntry{Seq: 1, Index: i, Name: n, Verdict: "allow", Line: s[0], Col: s[1], Sites: [][2]int{s}})
	}
	return out
}

// branch is a when() the run evaluated: needle finds its "(".
func branch(t *testing.T, code, needle, label string, value bool) scenario.BranchEntry {
	t.Helper()
	s := site(t, code, needle)
	return scenario.BranchEntry{Line: s[0], Col: s[1], Label: label, Value: value}
}

func calls(t *testing.T, names ...string) []scenario.CallEntry {
	t.Helper()
	needles := make([]string, len(names))
	for i, n := range names {
		needles[i] = n + "("
	}
	return callsIn(t, coverageCode, needles...)
}

func completed(cs []scenario.CallEntry, bs ...scenario.BranchEntry) scenario.Result {
	return scenario.Result{Status: scenario.StatusCompleted, Calls: cs, Branches: bs}
}

// A node's badge is the number of runs that reached it, not of the calls made
// there: bar runs three times in each of the two runs, and is reached by two.
func TestCoverageCountsRunsNotCalls(t *testing.T) {
	g := generate(t, coverageCode)
	loop := calls(t, "foo", "bar")
	loop = append(loop, loop[1], loop[1])
	loop[2].Index, loop[3].Index = 2, 3
	yes := branch(t, coverageCode, `when("zweig"`, "zweig", true)
	no := branch(t, coverageCode, `when("zweig"`, "zweig", false)
	runs := []scenario.Result{
		completed(loop, no),
		completed(loop, no),
		completed(calls(t, "foo", "bar", "baz"), yes),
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

// A node no run reached is skipped, and one the runs leave open is idle:
// idle is not skipped, and calls of a child agent name nothing on this
// diagram and do not count.
func TestCoverageSkipsWhatNoRunReaches(t *testing.T) {
	g := generate(t, coverageCode)
	cs := calls(t, "foo", "bar")
	child := calls(t, "baz")[0]
	child.Agent, child.Index = "kind", 9
	no := branch(t, coverageCode, `when("zweig"`, "zweig", false)
	st := Coverage(g, []scenario.Result{completed(append(cs, child), no)}, []string{"a"})
	if n := st.Nodes["/code:baz"]; n.Status != StatusSkipped || n.Badge != "" {
		t.Errorf("baz = %+v, want skipped", n)
	}
	for id, s := range st.Edges {
		if s != EdgeDone {
			t.Errorf("edge %s = %s", id, s)
		}
	}
	// The same run without its branch log: the branch is not known to have
	// been taken either way, so baz may or may not have run, and says nothing.
	st = Coverage(g, []scenario.Result{completed(cs)}, []string{"a"})
	if n := st.Nodes["/code:baz"]; n.Status != StatusSkipped {
		// baz is an unvisited call: it provably did not happen.
		t.Errorf("baz = %+v, a call that was not made is skipped", n)
	}
	if n := st.Nodes["/end:1"]; n.Status != StatusDone {
		t.Errorf("end = %+v: every way from the start ends there", n)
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

const endsCode = `const z = foo(1);
if (when("bezahlt", z.ok)) {
  return 1;
}
return 2;
`

// The two ends of a branch are told apart by what the run saw, not guessed: a
// run that took the arm proves its end, and without the log the ends are left
// open (idle), never marked skipped.
func TestCoverageEndsFromObservedBranches(t *testing.T) {
	g := generate(t, endsCode)
	cs := func() []scenario.CallEntry { return callsIn(t, endsCode, "foo(") }
	yes := branch(t, endsCode, `when("bezahlt"`, "bezahlt", true)
	no := branch(t, endsCode, `when("bezahlt"`, "bezahlt", false)

	st := Coverage(g, []scenario.Result{completed(cs(), yes), completed(cs(), no)}, []string{"y", "n"})
	for id, want := range map[string]string{"/end:1": "1×", "/end:2": "1×", "/branch:bezahlt": "2×"} {
		if n := st.Nodes[id]; n.Status != StatusDone || n.Badge != want {
			t.Errorf("%s = %+v, want done %s", id, n, want)
		}
	}
	if st.Nodes["/end:1"].Message != "y" || st.Nodes["/end:2"].Message != "n" {
		t.Errorf("ends = %+v %+v", st.Nodes["/end:1"], st.Nodes["/end:2"])
	}

	only := Coverage(g, []scenario.Result{completed(cs(), yes)}, []string{"y"})
	if n := only.Nodes["/end:2"]; n.Status != StatusSkipped {
		t.Errorf("the arm no run took = %+v, want skipped", n)
	}

	old := Coverage(g, []scenario.Result{completed(cs()), completed(cs())}, []string{"y", "n"})
	for _, id := range []string{"/end:1", "/end:2"} {
		if n := old.Nodes[id]; n.Status != StatusIdle {
			t.Errorf("%s without a branch log = %+v, want idle: it is not known", id, n)
		}
	}
	// Every way from the call to the end passes the branch, log or no log.
	if n := old.Nodes["/branch:bezahlt"]; n.Status != StatusDone || n.Badge != "2×" {
		t.Errorf("branch without a log = %+v, want done 2×", n)
	}
}

// A run that did not complete proves nothing past its last call: the end is
// not reached by a script that failed after the call, was refused, or waits.
func TestCoverageStopsAtTheLastCallOfARunThatDidNotComplete(t *testing.T) {
	g := generate(t, endsCode)
	yes := branch(t, endsCode, `when("bezahlt"`, "bezahlt", true)
	for name, r := range map[string]scenario.Result{
		"failed after the call": {Status: scenario.StatusFailed, Calls: callsIn(t, endsCode, "foo(")},
		"waiting":               {Status: scenario.StatusWaiting, Calls: callsIn(t, endsCode, "foo(")},
		"failed with a branch":  {Status: scenario.StatusFailed, Calls: callsIn(t, endsCode, "foo("), Branches: []scenario.BranchEntry{yes}},
	} {
		st := Coverage(g, []scenario.Result{r}, []string{"r"})
		if n := st.Nodes["/code:foo"]; n.Status != StatusDone {
			t.Errorf("%s: foo = %+v", name, n)
		}
		for _, id := range []string{"/end:1", "/end:2"} {
			if n := st.Nodes[id]; n.Status != StatusSkipped {
				t.Errorf("%s: %s = %+v, want skipped: the run ended before it", name, id, n)
			}
		}
	}

	denied := callsIn(t, endsCode, "foo(")
	denied[0].Verdict = "deny"
	st := Coverage(g, []scenario.Result{{Status: scenario.StatusFailed, Calls: denied}}, []string{"r"})
	if n := st.Nodes["/end:1"]; n.Status == StatusDone {
		t.Errorf("a denied call reached the end: %+v", n)
	}
}

const nestedCode = `const a = foo(1);
if (when("a", a > 1)) {
  if (when("b", a > 2)) {
    return 1;
  }
}
bar(a);
`

// A pure-code arm is not credited by a shortest-route guess: with a true and
// b false the run goes through the inner branch's else and on to bar, and the
// outer else edge was never taken.
func TestCoverageDoesNotCreditAnUntakenArm(t *testing.T) {
	g := generate(t, nestedCode)
	r := completed(callsIn(t, nestedCode, "foo(", "bar("),
		branch(t, nestedCode, `when("a"`, "a", true), branch(t, nestedCode, `when("b"`, "b", false))
	st := Coverage(g, []scenario.Result{r}, []string{"r"})
	if e := st.Edges["/branch:a#else->/code:bar"]; e != "" {
		t.Errorf("the outer else edge = %q: the run never took it", e)
	}
	for id, want := range map[string]string{"/branch:a": StatusDone, "/branch:b": StatusDone, "/end:1": StatusSkipped, "/code:bar": StatusDone} {
		if n := st.Nodes[id]; n.Status != want {
			t.Errorf("%s = %+v, want %s", id, n, want)
		}
	}
	if e := st.Edges["/branch:b#else->/code:bar"]; e != EdgeDone {
		t.Errorf("the inner else edge = %q, want done", e)
	}
}

const whenLoopCode = `for (const x of [1, 2, 3]) {
  const v = foo(x);
  if (when("gross", v > 1)) {
    bar(v);
  }
}
`

// A when() in a loop is evaluated again and again and takes both ways: both
// arms count, and a run that took only one proves only that one.
func TestCoverageOfAWhenInALoop(t *testing.T) {
	g := generate(t, whenLoopCode)
	cs := callsIn(t, whenLoopCode, "foo(", "bar(")
	cs = append(cs, cs[0])
	cs[2].Index = 2
	both := completed(cs, branch(t, whenLoopCode, `when("gross"`, "gross", false), branch(t, whenLoopCode, `when("gross"`, "gross", true))
	st := Coverage(g, []scenario.Result{both}, []string{"r"})
	if n := st.Nodes["/code:bar"]; n.Status != StatusDone {
		t.Errorf("bar = %+v", n)
	}
	for id, s := range st.Edges {
		if s != EdgeDone {
			t.Errorf("edge %s = %s", id, s)
		}
	}

	onlyFalse := completed(callsIn(t, whenLoopCode, "foo("), branch(t, whenLoopCode, `when("gross"`, "gross", false))
	st = Coverage(g, []scenario.Result{onlyFalse}, []string{"r"})
	if n := st.Nodes["/code:bar"]; n.Status != StatusSkipped {
		t.Errorf("bar = %+v, want skipped: the condition was never true", n)
	}
}

const switchCode = `switch (when("art", foo(1))) {
  case "a":
    bar(1);
    break;
  case "b":
    baz(1);
    break;
}
`

// A switch's when() carries the discriminant, not a verdict: the switch was
// reached, no arm is known, and the case whose call was made is what proves
// the way.
func TestCoverageOfASwitch(t *testing.T) {
	g := generate(t, switchCode)
	r := completed(callsIn(t, switchCode, "foo(", "bar("), branch(t, switchCode, `when("art"`, "art", true))
	st := Coverage(g, []scenario.Result{r}, []string{"r"})
	if n := st.Nodes["/branch:art"]; n.Status != StatusDone {
		t.Errorf("switch = %+v", n)
	}
	if n := st.Nodes["/code:bar"]; n.Status != StatusDone {
		t.Errorf("bar = %+v", n)
	}
	if n := st.Nodes["/code:baz"]; n.Status != StatusSkipped {
		t.Errorf("baz = %+v, want skipped: its call was not made", n)
	}
}
