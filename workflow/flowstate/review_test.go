package flowstate

import "testing"

const twoArms = `
stage("a");
const r = all([() => agent("anschreiben", {}), () => agent("klassifizieren", {})], { timeout: 1000 });
stage("b");
`

// armsRun starts both arms and waits at the fork; started and finished events
// are keyed to each arm's spawn.
func armsRun(t *testing.T) (*run, [2]Event) {
	r := newRun(t, twoArms, "r")
	r.stage(`stage("a"`)
	var sp [2]Event
	for i, n := range []string{`agent("anschreiben"`, `agent("klassifizieren"`} {
		r.call(n, "wf.spawn", "allow")
		r.add(Event{Type: "agent_started", Keyed: true, Name: []string{"anschreiben", "klassifizieren"}[i]})
		sp[i] = r.events[len(r.events)-1]
	}
	r.call(`all([`, "wf.wait", "suspended")
	return r, sp
}

func finish(sp Event, status, cause string) Event {
	return Event{Type: "agent_finished", Seq: sp.Seq, Index: sp.Index, Keyed: true, Name: sp.Name, Status: status, Cause: cause}
}

// Review finding 1: a child whose start event was not read (the first phase
// writes it before the steps) still ends the way its end says.
func TestFinishWithoutStartIsApplied(t *testing.T) {
	g := generate(t, twoArms)
	r, sp := armsRun(t)
	var ev []Event
	for _, e := range r.events {
		if e.Type != "agent_started" {
			ev = append(ev, e)
		}
	}
	ev = append(ev, finish(sp[0], "failed", ""))
	st := Fold(g, AgentView{Status: "waiting"}, ev)
	if n := st.Nodes["a/agent:anschreiben"]; n.Status != StatusError || n.Message != "fehlgeschlagen" {
		t.Errorf("arm = %+v", n)
	}
}

// Findings 4 and 6: the loser the engine cancelled is skipped, not red, and
// the fork's edge into each arm that ran is marked, the second arm included.
func TestCancelledLoserIsSkippedAndEveryArmEdgeIsMarked(t *testing.T) {
	g := generate(t, twoArms)
	r, sp := armsRun(t)
	r.events = append(r.events, finish(sp[0], "completed", ""), finish(sp[1], "killed", "cancelled"))
	st := Fold(g, AgentView{Status: "waiting"}, r.events)
	status(t, st, "a/agent:anschreiben", StatusDone)
	if n := status(t, st, "a/agent:klassifizieren", StatusSkipped); n.Message != "abgebrochen" {
		t.Errorf("message = %q", n.Message)
	}
	edge(t, st, "a/fork:1#out->a/agent:anschreiben", EdgeDone)
	edge(t, st, "a/fork:1#out->a/agent:klassifizieren", EdgeDone)

	// Killed by a person is a failure of the arm.
	r2, sp2 := armsRun(t)
	r2.events = append(r2.events, finish(sp2[1], "killed", ""))
	st = Fold(g, AgentView{Status: "waiting"}, r2.events)
	status(t, st, "a/agent:klassifizieren", StatusError)
}

func TestRunningArmsHaveActiveEdges(t *testing.T) {
	g := generate(t, twoArms)
	r, _ := armsRun(t)
	st := Fold(g, AgentView{Status: "waiting"}, r.events)
	status(t, st, "a/agent:anschreiben", StatusRunning)
	status(t, st, "a/agent:klassifizieren", StatusRunning)
	edge(t, st, "a/fork:1#out->a/agent:klassifizieren", EdgeActive)
}

// Finding 2: granted and then failing is a failure.
func TestApprovedThenFailedIsAnError(t *testing.T) {
	code := readExample(t)
	r := upToApproval(t, code)
	r.callErr(`approve("finance"`, "approve:finance", "approved", "handler fehlgeschlagen")
	r.add(Event{Type: "approval", Keyed: true, ApprovalID: "a1", Role: "finance"})
	r.add(Event{Type: "approval_decided", Keyed: true, ApprovalID: "a1", Status: "approved"})
	st := Fold(generate(t, code), AgentView{Status: "failed", Failure: "x"}, r.events)
	if n := status(t, st, nApproval, StatusError); n.Message != "handler fehlgeschlagen" {
		t.Errorf("message = %q", n.Message)
	}
}

// Finding 3: the failure of a run whose last call went well is on the last node.
func TestFailureAfterTheLastGoodCall(t *testing.T) {
	code := readExample(t)
	r := newRun(t, code, "r")
	r.agent(`agent("klassifizieren"`).stage(`stage("prüfung"`).stage(`stage("rechnung"`).call(`createInvoice(k`, "createInvoice", "allow")
	st := Fold(generate(t, code), AgentView{Status: "failed", Failure: "TypeError: x is undefined"}, r.events)
	if n := status(t, st, nInvoice, StatusError); n.Message != "TypeError: x is undefined" {
		t.Errorf("message = %q", n.Message)
	}
}

func TestPausedWaitingNodeIsAWarning(t *testing.T) {
	code := readExample(t)
	r := upToApproval(t, code)
	r.call(`approve("finance"`, "approve:finance", "suspended")
	r.add(Event{Type: "approval", Keyed: true, ApprovalID: "a1", Role: "finance"})
	st := Fold(generate(t, code), AgentView{Status: "paused"}, r.events)
	if n := status(t, st, nApproval, StatusWarning); n.Message != "pausiert" {
		t.Errorf("message = %q", n.Message)
	}
}

// Finding 5: one function called from two places in one box is one pass; the
// same call coming again is the next pass.
func TestPassesAreCountedBySite(t *testing.T) {
	code := `
const a = work(1) + work(2);
return a;
`
	g := generate(t, code)
	r := newRun(t, code, "r")
	r.call(`work(1`, "work", "allow").call(`work(2`, "work", "allow")
	st := Fold(g, AgentView{Status: "running"}, r.events)
	for id, n := range st.Nodes {
		if n.Badge != "" {
			t.Errorf("%s shows %s for one pass", id, n.Badge)
		}
	}
}

func TestSameFunctionTwiceShareOneNode(t *testing.T) {
	code := "const a = work(1) + work(2);\nreturn a;\n"
	g := generate(t, code)
	r := newRun(t, code, "r")
	r.call(`work(1`, "work", "allow").call(`work(2`, "work", "allow")
	st := Fold(g, AgentView{Status: "running"}, r.events)
	done := 0
	for _, n := range st.Nodes {
		if n.Status == StatusDone {
			done++
		}
	}
	if done != 1 {
		t.Errorf("%d nodes done; the two calls should sit in one box: %v", done, st.Nodes)
	}
}
