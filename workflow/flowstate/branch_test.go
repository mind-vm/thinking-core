package flowstate

import (
	"testing"
	"time"
)

// branchEv is the "branch" event of a when() whose "(" follows the needle.
func (r *run) branch(needle, label string, value bool) *run {
	if len(r.events) == 0 {
		r.step()
	}
	r.events = append(r.events, Event{Type: "branch", RunID: r.id, Label: label, Value: value,
		Sites: [][2]int{site(r.t, r.code, needle)}})
	return r
}

const pureArms = `const a = foo(1);
let y;
if (when("x", input.a)) { y = 1 } else { y = 2 }
bar(y);
`

const returnsCode = `const a = foo(1);
if (when("ok", a)) {
  return 1;
}
return 2;
`

// A branch whose arms are plain code leaves the calls around it with two equal
// routes, and the guess keeps neither. The observed arm is the only evidence
// there is, so the edge it went over is done and the other is not.
func TestObservedArmOfAPureCodeBranch(t *testing.T) {
	g := generate(t, pureArms)
	cur := AgentView{Status: "waiting"}
	for _, branchSeen := range []bool{true, false} {
		r := newRun(t, pureArms, "r1").call("foo(", "f", "allow").branch(`when("x"`, "x", branchSeen).call("bar(", "b", "suspended")
		st := Fold(g, cur, r.events)
		status(t, st, "/branch:x", StatusDone)
		taken, other := "/branch:x#when:x->/code:bar", "/branch:x#else->/code:bar"
		if !branchSeen {
			taken, other = other, taken
		}
		edge(t, st, taken, EdgeActive) // bar is the call it waits at
		edge(t, st, other, "")
	}
	// The same feed without the event is what the guess made of it: neither arm.
	st := Fold(g, cur, newRun(t, pureArms, "r1").call("foo(", "f", "allow").call("bar(", "b", "suspended").events)
	edge(t, st, "/branch:x#when:x->/code:bar", "")
	edge(t, st, "/branch:x#else->/code:bar", "")
}

// Both values seen at one place (a loop) leave both arms open.
func TestBothObservedValuesKeepBothArms(t *testing.T) {
	g := generate(t, pureArms)
	r := newRun(t, pureArms, "r1").call("foo(", "f", "allow").
		branch(`when("x"`, "x", true).branch(`when("x"`, "x", false).call("bar(", "b", "allow")
	st := Fold(g, AgentView{Status: "completed"}, r.events)
	edge(t, st, "/branch:x#when:x->/code:bar", EdgeDone)
	edge(t, st, "/branch:x#else->/code:bar", EdgeDone)
}

// Two returns are two ends no call tells apart; the arm the run took does.
func TestObservedArmChoosesTheEnd(t *testing.T) {
	g := generate(t, returnsCode)
	ends := 0
	for _, n := range g.Nodes {
		if n.Type == "end" {
			ends++
		}
	}
	if ends < 2 {
		t.Skipf("the diagram has %d end", ends)
	}
	done := func(st State) (n int) {
		for id, s := range st.Nodes {
			if len(id) > 4 && id[:4] == "/end" && s.Status == StatusDone {
				n++
			}
		}
		return n
	}
	cur := AgentView{Status: "completed"}
	if n := done(Fold(g, cur, newRun(t, returnsCode, "r1").call("foo(", "f", "allow").events)); n != 0 {
		t.Errorf("without the branch event %d ends are done, want the guess to leave them idle", n)
	}
	for _, v := range []bool{true, false} {
		st := Fold(g, cur, newRun(t, returnsCode, "r1").call("foo(", "f", "allow").branch(`when("ok"`, "ok", v).events)
		if n := done(st); n != 1 {
			t.Errorf("value %v: %d ends done, want exactly the one it went to: %+v", v, n, st.Nodes)
		}
	}
}

// A branch event of an earlier run says nothing of the current one.
func TestBranchOfAnEarlierRunIsIgnored(t *testing.T) {
	g := generate(t, pureArms)
	old := newRun(t, pureArms, "r0").call("foo(", "f", "allow").branch(`when("x"`, "x", true).call("bar(", "b", "allow")
	cur := newRun(t, pureArms, "r1").call("foo(", "f", "allow").call("bar(", "b", "suspended")
	st := Fold(g, AgentView{Status: "waiting", WakeAt: &time.Time{}}, append(old.events, cur.events...))
	edge(t, st, "/branch:x#when:x->/code:bar", "")
}
