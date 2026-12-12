package flowstate

import (
	"strings"
	"testing"
)

const loopCode = `
let i = 0;
while (when("weiter", i < 3)) {
  work(i);
  i++;
}
finish();
`

func TestLoopBadge(t *testing.T) {
	g := generate(t, loopCode)
	r := newRun(t, loopCode, "r")
	for i := 0; i < 3; i++ {
		r.call(`work(i`, "work", "allow")
	}
	r.call(`finish(`, "finish", "allow")
	st := Fold(g, AgentView{Status: "completed"}, r.events)

	work := status(t, st, "/code:work", StatusDone)
	if work.Badge != "3×" {
		t.Errorf("body badge = %q, want 3×", work.Badge)
	}
	if n := st.Nodes["/branch:weiter"]; n.Badge != "3×" {
		t.Errorf("loop badge = %q, want the 3 iterations, not the 4 evaluations", n.Badge)
	}
	if n := st.Nodes["/code:finish"]; n.Badge != "" || n.Status != StatusDone {
		t.Errorf("after the loop = %+v", n)
	}
	golden(t, "loop_badge", st)
}

func TestLoopStillRunningSkipsNothing(t *testing.T) {
	g := generate(t, loopCode)
	r := newRun(t, loopCode, "r")
	r.call(`work(i`, "work", "allow").call(`work(i`, "work", "allow")
	st := Fold(g, AgentView{Status: "running"}, r.events)
	// The loop may exit after this pass: what follows it is not skipped.
	status(t, st, "/code:finish", StatusIdle)
	if st.Nodes["/code:work"].Badge != "2×" {
		t.Errorf("badge = %q", st.Nodes["/code:work"].Badge)
	}
}

const catchCode = `
try {
  risky();
} catch (e) {
  rescue(e);
}
after();
`

func TestExceptionPathGoesThroughTheCatch(t *testing.T) {
	g := generate(t, catchCode)
	r := newRun(t, catchCode, "r")
	r.callErr(`risky(`, "risky", "allow", "kaputt").call(`rescue(e`, "rescue", "allow").call(`after(`, "after", "allow")
	st := Fold(g, AgentView{Status: "completed"}, r.events)

	if n := status(t, st, "/code:risky", StatusError); n.Message != "kaputt" {
		t.Errorf("message = %q", n.Message)
	}
	status(t, st, "/code:rescue", StatusDone)
	status(t, st, "/code:after", StatusDone)
	edge(t, st, "/code:risky#error->/code:rescue", EdgeError)
	golden(t, "exception_through_catch", st)
}

func TestSuccessfulTrySkipsTheCatchOnlyOnceTheRunIsOver(t *testing.T) {
	g := generate(t, catchCode)
	r := newRun(t, catchCode, "r")
	r.call(`risky(`, "risky", "allow").call(`after(`, "after", "allow")

	running := Fold(g, AgentView{Status: "running"}, r.events)
	status(t, running, "/code:rescue", StatusIdle)
	edge(t, running, "/code:risky#error->/code:rescue", "")

	done := Fold(g, AgentView{Status: "completed"}, r.events)
	status(t, done, "/code:rescue", StatusSkipped)
	status(t, done, "/code:after", StatusDone)
}

const raceCode = `
stage("a");
const r = all([() => agent("anschreiben", {}), () => agent("klassifizieren", {})]);
stage("b");
`

// The second arm is reached from the fork, not from the first arm.
func TestParallelArmsBothRun(t *testing.T) {
	g := generate(t, raceCode)
	r := newRun(t, raceCode, "r")
	r.stage(`stage("a"`)
	r.call(`agent("anschreiben"`, "wf.spawn", "allow")
	r.call(`agent("klassifizieren"`, "wf.spawn", "allow")
	r.call(`all([`, "wf.wait", "allow")
	r.stage(`stage("b"`)
	st := Fold(g, AgentView{Status: "completed"}, r.events)
	for _, id := range []string{"a/agent:anschreiben", "a/agent:klassifizieren", "a/join:1", "a/fork:1", "b/stage:b"} {
		status(t, st, id, StatusDone)
	}
	edge(t, st, "a/fork:1#out->a/agent:klassifizieren", EdgeDone)
	edge(t, st, "a/agent:anschreiben#out->a/join:1", EdgeDone)
	edge(t, st, "a/agent:klassifizieren#out->a/join:1", EdgeDone)
}

const ambiguousCode = `
a();
if (when("x", input.x)) { } else { }
b();
`

// Two routes of equal length with no call on either: which arm was taken is
// not knowable, so neither is drawn.
func TestAmbiguousRouteMarksOnlyWhatIsShared(t *testing.T) {
	g := generate(t, ambiguousCode)
	r := newRun(t, ambiguousCode, "r")
	r.call(`a(`, "a", "allow").call(`b(`, "b", "allow")
	st := Fold(g, AgentView{Status: "running"}, r.events)
	status(t, st, "/code:a", StatusDone)
	status(t, st, "/code:b", StatusDone)
	for id, s := range st.Edges {
		if s == EdgeDone && strings.Contains(id, "when:") {
			t.Errorf("an arm edge %s was drawn although the run does not say", id)
		}
	}
	for id, n := range st.Nodes {
		if n.Status == StatusSkipped {
			t.Errorf("%s skipped on an ambiguous route", id)
		}
	}
}

func TestVisitNoRouteLeadsToIsMarkedAlone(t *testing.T) {
	g := generate(t, readExample(t))
	st := Replay(g, []Visit{{Node: nClassify, Status: StatusDone}, {Node: nEndOpen, Status: StatusDone}})
	status(t, st, nEndOpen, StatusDone)
	status(t, st, nStage1, StatusIdle)
}

func TestReplayIsDeterministicAndKeepsEveryNode(t *testing.T) {
	g := generate(t, readExample(t))
	v := []Visit{{Node: nClassify, Status: StatusDone}, {Node: nStage1, Status: StatusDone}, {Node: "no/such:node", Status: StatusDone}}
	a, b := Replay(g, v), Replay(g, v)
	if len(a.Nodes) != len(g.Nodes) {
		t.Fatalf("nodes %d of %d", len(a.Nodes), len(g.Nodes))
	}
	for id := range a.Nodes {
		if a.Nodes[id] != b.Nodes[id] {
			t.Fatalf("%s differs between two replays", id)
		}
	}
}
