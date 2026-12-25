package flowstate

import (
	"testing"
)

const (
	nClassify = "/agent:klassifizieren"
	nStage1   = "prüfung/stage:prüfung"
	nBranch   = "prüfung/branch:über Limit"
	nApproval = "prüfung/approval:finance"
	nReject   = "prüfung/end:1"
	nStage2   = "rechnung/stage:rechnung"
	nInvoice  = "rechnung/code:createInvoice"
	nFork     = "rechnung/fork:1"
	nWrite    = "rechnung/agent:anschreiben"
	nJoin     = "rechnung/join:1"
	nStage3   = "versand/stage:versand"
	nNotify1  = "versand/effect:notify"
	nStage4   = "zahlung/stage:zahlung"
	nSleep    = "zahlung/wait:signal zahlungseingang"
	nPaidBr   = "zahlung/branch:bezahlt"
	nEndPaid  = "zahlung/end:1"
	nNotify2  = "zahlung/effect:notify"
	nEndOpen  = "zahlung/end:2"

	eOver   = nBranch + "#when:über Limit->" + nApproval
	eElse   = nBranch + "#else->" + nStage2
	eRej    = nApproval + "#rejected->" + nReject
	eAppr   = nApproval + "#approved->" + nStage2
	eToStep = nStage1 + "#out->" + nBranch
)

// upToApproval is the start of every run of the lead example whose invoice is
// above the limit: the classifier, the stage and the approval question.
func upToApproval(t *testing.T, code string) *run {
	r := newRun(t, code, "run-1")
	r.agent(`agent("klassifizieren"`).stage(`stage("prüfung"`)
	return r
}

func TestWaitingForFinance(t *testing.T) {
	code := readExample(t)
	g := generate(t, code)
	r := upToApproval(t, code)
	r.call(`approve("finance"`, "approve:finance", "suspended")
	r.add(Event{Type: "approval", Keyed: true, ApprovalID: "a1", Role: "finance"})

	st := Fold(g, AgentView{CodeHash: "h", Status: "waiting"}, r.events)

	status(t, st, nClassify, StatusDone)
	status(t, st, nStage1, StatusDone)
	status(t, st, nBranch, StatusDone)
	n := status(t, st, nApproval, StatusRunning)
	if n.Message != "wartet auf finance" {
		t.Errorf("message = %q", n.Message)
	}
	edge(t, st, eOver, EdgeActive)
	edge(t, st, eToStep, EdgeDone)
	// The merge point is where both arms meet: the run may simply not be
	// there yet, so it must not read as skipped.
	status(t, st, nStage2, StatusIdle)
	status(t, st, nReject, StatusIdle)
	if st.CodeHash != "h" {
		t.Errorf("code hash = %q", st.CodeHash)
	}
	if len(st.Nodes) != len(g.Nodes) {
		t.Errorf("snapshot lists %d nodes of %d", len(st.Nodes), len(g.Nodes))
	}
	golden(t, "waiting_finance", st)
}

func TestApprovedThenOn(t *testing.T) {
	code := readExample(t)
	g := generate(t, code)
	r := upToApproval(t, code)
	r.call(`approve("finance"`, "approve:finance", "granted")
	r.add(Event{Type: "approval", Keyed: true, ApprovalID: "a1", Role: "finance"})
	r.add(Event{Type: "approval_decided", Keyed: true, ApprovalID: "a1", Status: "approved"})
	r.stage(`stage("rechnung"`).call(`createInvoice(k`, "createInvoice", "allow")

	st := Fold(g, AgentView{Status: "running"}, r.events)
	status(t, st, nApproval, StatusDone)
	edge(t, st, eAppr, EdgeDone)
	edge(t, st, eRej, "")
	status(t, st, nReject, StatusSkipped)
	status(t, st, nStage2, StatusDone)
	status(t, st, nInvoice, StatusDone)
}

// finishLimitFree is a full run below the limit: no approval, the invoice,
// the mail and a payment that has not come.
func finishUnderLimit(t *testing.T, code string, status string) *run {
	r := newRun(t, code, "run-1")
	r.agent(`agent("klassifizieren"`).stage(`stage("prüfung"`)
	r.stage(`stage("rechnung"`).call(`createInvoice(k`, "createInvoice", "allow")
	// The key has no node on the diagram, and its call account must not
	// disturb the ones that have.
	r.call(`correlate(rechnung.id`, "wf.correlate", "allow")
	r.call(`agent("anschreiben"`, "wf.spawn", "allow")
	r.add(Event{Type: "agent_started", Keyed: true, Name: "anschreiben"})
	spawn := r.events[len(r.events)-1]
	r.call(`all([`, "wf.wait", "allow")
	r.events = append(r.events, Event{Type: "agent_finished", Seq: spawn.Seq, Index: spawn.Index, Keyed: true, Name: "anschreiben", Status: "completed"})
	r.stage(`stage("versand"`)
	r.call(`notify(k.email, "Rechnung`, "notify", "allow")
	r.add(Event{Type: "effect_queued", Keyed: true, Name: "notify"})
	r.add(Event{Type: "effect_delivered", Keyed: true, Name: "notify"})
	r.stage(`stage("zahlung"`)
	r.call(`signal("zahlungseingang"`, "wf.signal", "allow")
	r.call(`notify(k.email, "Zahlungserinnerung`, "notify", "allow")
	r.add(Event{Type: "effect_queued", Keyed: true, Name: "notify"})
	return r
}

func TestUnderLimitCompleted(t *testing.T) {
	code := readExample(t)
	g := generate(t, code)
	r := finishUnderLimit(t, code, "completed")
	st := Fold(g, AgentView{Status: "completed"}, r.events)

	for _, id := range []string{nClassify, nStage1, nBranch, nStage2, nInvoice, nWrite, nJoin, nStage3, nNotify1, nStage4, nSleep, nPaidBr, nEndOpen} {
		status(t, st, id, StatusDone)
	}
	status(t, st, nNotify2, StatusQueued)
	status(t, st, nApproval, StatusSkipped)
	status(t, st, nReject, StatusSkipped)
	status(t, st, nEndPaid, StatusSkipped)
	edge(t, st, eElse, EdgeDone)
	edge(t, st, eOver, "")
	golden(t, "under_limit_completed", st)
}

func TestRejected(t *testing.T) {
	code := readExample(t)
	g := generate(t, code)
	r := upToApproval(t, code)
	r.call(`approve("finance"`, "approve:finance", "declined")
	r.add(Event{Type: "approval", Keyed: true, ApprovalID: "a1", Role: "finance"})
	r.add(Event{Type: "approval_decided", Keyed: true, ApprovalID: "a1", Status: "denied"})

	st := Fold(g, AgentView{Status: "completed"}, r.events)
	n := status(t, st, nApproval, StatusError)
	if n.Message != "abgelehnt" {
		t.Errorf("message = %q", n.Message)
	}
	status(t, st, nReject, StatusDone)
	edge(t, st, eRej, EdgeDone)
	edge(t, st, eAppr, "")
	for _, id := range []string{nStage2, nInvoice, nFork, nWrite, nJoin, nStage3, nNotify1, nSleep, nEndPaid, nEndOpen} {
		status(t, st, id, StatusSkipped)
	}
	golden(t, "rejected", st)
}

func TestExpiredApprovalSaysSo(t *testing.T) {
	code := readExample(t)
	r := upToApproval(t, code)
	r.call(`approve("finance"`, "approve:finance", "declined")
	r.add(Event{Type: "approval", Keyed: true, ApprovalID: "a1"})
	r.add(Event{Type: "approval_decided", Keyed: true, ApprovalID: "a1", Status: "expired"})
	st := Fold(generate(t, code), AgentView{Status: "running"}, r.events)
	if n := st.Nodes[nApproval]; n.Status != StatusError || n.Message != "Frist abgelaufen" {
		t.Errorf("approval = %+v", n)
	}
}

func TestAllTimeout(t *testing.T) {
	code := readExample(t)
	g := generate(t, code)
	r := newRun(t, code, "run-1")
	r.agent(`agent("klassifizieren"`).stage(`stage("prüfung"`)
	r.stage(`stage("rechnung"`).call(`createInvoice(k`, "createInvoice", "allow")
	r.call(`agent("anschreiben"`, "wf.spawn", "allow")
	r.add(Event{Type: "agent_started", Keyed: true, Name: "anschreiben"})
	spawn := r.events[len(r.events)-1]
	r.call(`all([`, "wf.wait", "suspended")

	waiting := Fold(g, AgentView{Status: "waiting"}, r.events)
	if n := status(t, waiting, nJoin, StatusRunning); n.Message != "wartet auf anschreiben" {
		t.Errorf("join message = %q", n.Message)
	}
	status(t, waiting, nWrite, StatusRunning)

	r.events = append(r.events, Event{Type: "wait_timeout", Stage: "rechnung"})
	r.events = append(r.events, Event{Type: "agent_finished", Seq: spawn.Seq, Index: spawn.Index, Keyed: true, Name: "anschreiben", Status: "killed"})
	// The wait is the same call again, now answered: its suspended account is
	// replaced, not followed by a second one.
	for i := range r.events {
		if r.events[i].Type == "call" && r.events[i].Verdict == "suspended" {
			r.events[i].Verdict = "allow"
		}
	}
	r.stage(`stage("versand"`)
	st := Fold(g, AgentView{Status: "running"}, r.events)
	if n := status(t, st, nJoin, StatusError); n.Message != "Frist abgelaufen" {
		t.Errorf("join message = %q", n.Message)
	}
	status(t, st, nStage3, StatusDone)
	golden(t, "all_timeout", st)
}

func TestWaitingForThePaymentSaysSo(t *testing.T) {
	code := readExample(t)
	r := finishUnderLimit(t, code, "")
	r.events = r.events[:len(r.events)-3] // back to the signal
	r.call(`signal("zahlungseingang"`, "wf.signal", "suspended")
	st := Fold(generate(t, code), AgentView{Status: "waiting"}, r.events)
	if n := st.Nodes[nSleep]; n.Status != StatusRunning || n.Message != "wartet auf Signal „zahlungseingang“" {
		t.Errorf("signal wait = %+v", n)
	}
}

func TestFailedCall(t *testing.T) {
	code := readExample(t)
	g := generate(t, code)
	r := newRun(t, code, "run-1")
	r.agent(`agent("klassifizieren"`).stage(`stage("prüfung"`).stage(`stage("rechnung"`)
	r.callErr(`createInvoice(k`, "createInvoice", "allow", "Buchhaltung nicht erreichbar")
	st := Fold(g, AgentView{Status: "failed", Failure: "Buchhaltung nicht erreichbar"}, r.events)
	if n := status(t, st, nInvoice, StatusError); n.Message != "Buchhaltung nicht erreichbar" {
		t.Errorf("message = %q", n.Message)
	}
	status(t, st, nStage2, StatusDone)
	status(t, st, nFork, StatusIdle)
	status(t, st, nEndOpen, StatusIdle)
	golden(t, "failed_call", st)
}

func TestDeniedCallIsAnError(t *testing.T) {
	code := readExample(t)
	r := newRun(t, code, "run-1")
	r.agent(`agent("klassifizieren"`).stage(`stage("prüfung"`).stage(`stage("rechnung"`)
	r.call(`createInvoice(k`, "createInvoice", "deny")
	st := Fold(generate(t, code), AgentView{Status: "running"}, r.events)
	if n := st.Nodes[nInvoice]; n.Status != StatusError || n.Message != "nicht erlaubt" {
		t.Errorf("invoice = %+v", n)
	}
}

func TestContinueAsNewShowsOnlyTheCurrentRun(t *testing.T) {
	code := readExample(t)
	g := generate(t, code)
	first := finishUnderLimit(t, code, "")
	events := append([]Event(nil), first.events...)
	second := newRun(t, code, "run-2")
	second.agent(`agent("klassifizieren"`)
	events = append(events, second.events...)

	st := Fold(g, AgentView{Status: "running"}, events)
	status(t, st, nClassify, StatusDone)
	status(t, st, nStage1, StatusIdle)
	status(t, st, nNotify2, StatusIdle)
	status(t, st, nEndOpen, StatusIdle)
	if len(st.Edges) != 0 {
		t.Errorf("edges of the run before: %v", st.Edges)
	}
	golden(t, "continue_as_new", st)
}

func TestNoEventsIsAllIdle(t *testing.T) {
	g := generate(t, readExample(t))
	st := Fold(g, AgentView{CodeHash: "h", Status: "created"}, nil)
	for id, n := range st.Nodes {
		if n.Status != StatusIdle || n.Message != "" || n.Badge != "" {
			t.Errorf("%s = %+v", id, n)
		}
	}
	if len(st.Nodes) != len(g.Nodes) || len(st.Edges) != 0 || st.Edges == nil {
		t.Errorf("nodes %d edges %v", len(st.Nodes), st.Edges)
	}
}

func TestSuspendedIsReplacedByLaterAccountButNotTheOtherWay(t *testing.T) {
	code := readExample(t)
	g := generate(t, code)
	r := upToApproval(t, code)
	r.call(`approve("finance"`, "approve:finance", "granted")
	// The same call again as suspended (a later re-run's account arriving
	// out of order) must not undo the finished one.
	ev := r.events[len(r.events)-1]
	ev.Verdict = "suspended"
	r.events = append(r.events, ev)
	st := Fold(g, AgentView{Status: "running"}, r.events)
	status(t, st, nApproval, StatusDone)
}

// The policy can ask about a call the script did not wrap in approve(): the
// question has no role, and the node it is on is not an approval.
func TestQuestionWithoutARole(t *testing.T) {
	code := readExample(t)
	r := finishUnderLimit(t, code, "")
	r.events = r.events[:len(r.events)-6] // back to the first mail
	r.call(`notify(k.email, "Rechnung`, "notify", "suspended")
	r.add(Event{Type: "approval", Keyed: true, ApprovalID: "a9"})
	st := Fold(generate(t, code), AgentView{Status: "waiting"}, r.events)
	if n := st.Nodes[nNotify1]; n.Status != StatusRunning || n.Message != "wartet auf Freigabe" {
		t.Errorf("mail = %+v", n)
	}
}

// A delivery nobody knows the outcome of must not look done or merely queued,
// and what a person says about it replaces that.
func TestUnclearDeliveryOnTheDiagram(t *testing.T) {
	code := readExample(t)
	g := generate(t, code)
	for outcome, want := range map[string]string{"": StatusError, "performed": StatusDone, "retry": StatusQueued, "abandon": StatusError, "cancel": StatusSkipped} {
		r := finishUnderLimit(t, code, "completed")
		r.add(Event{Type: "effect_unclear", Keyed: true, Name: "notify", Error: "no answer"})
		if outcome != "" {
			r.add(Event{Type: "effect_resolved", Keyed: true, Name: "notify", Status: outcome})
		}
		status(t, Fold(g, AgentView{Status: "completed"}, r.events), nNotify2, want)
	}
}
