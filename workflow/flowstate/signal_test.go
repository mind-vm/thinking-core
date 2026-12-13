package flowstate

import (
	"testing"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// A join and a signal in one stage: the case that tells a signal's timeout from
// a join's, because the stage is all the two events could be matched by.
const signalCode = `stage("rechnung");
const ergebnis = all([() => agent("anschreiben", { kunde: 1 })], { timeout: ms("10m") });
const z = signal("zahlungseingang", { timeout: ms("30d") });
stage("danach");
notify(z.payload);
`

const (
	nSigJoin = "rechnung/join:1"
	nSigWait = "rechnung/wait:signal zahlungseingang"
	nSigNext = "danach/stage:danach"
)

// upToSignal is the run that has finished its join and now calls signal().
func upToSignal(t *testing.T) *run {
	r := newRun(t, signalCode, "run-1")
	r.stage(`stage("rechnung"`)
	r.call(`agent("anschreiben"`, "wf.spawn", "allow")
	r.add(Event{Type: "agent_started", Keyed: true, Name: "anschreiben"})
	spawn := r.events[len(r.events)-1]
	r.events = append(r.events, Event{Type: "agent_finished", Seq: spawn.Seq, Index: spawn.Index, Keyed: true, Name: "anschreiben", Status: "completed"})
	r.call(`all([`, "wf.wait", "allow")
	return r
}

func TestWaitingForASignal(t *testing.T) {
	g := generate(t, signalCode)
	r := upToSignal(t)
	r.call(`signal("zahlungseingang"`, "wf.signal", "suspended")
	st := Fold(g, AgentView{Status: "waiting"}, r.events)
	if n := status(t, st, nSigWait, StatusRunning); n.Message != "wartet auf Signal „zahlungseingang“" {
		t.Errorf("message = %q", n.Message)
	}
	status(t, st, nSigJoin, StatusDone)
	golden(t, "signal_waiting", st)
}

func TestSignalDeliveredIsDone(t *testing.T) {
	g := generate(t, signalCode)
	r := upToSignal(t)
	// The wait is the same call again, answered: the suspended account is
	// replaced and the script goes on.
	r.call(`signal("zahlungseingang"`, "wf.signal", "allow")
	r.stage(`stage("danach"`)
	st := Fold(g, AgentView{Status: "running"}, r.events)
	if n := status(t, st, nSigWait, StatusDone); n.Message != "" {
		t.Errorf("message = %q", n.Message)
	}
	status(t, st, nSigNext, StatusDone)
	golden(t, "signal_delivered", st)
}

// A timeout is one of the two outcomes the script asked for, so it is not an
// error, and the join of the same stage (which finished in time) is not
// touched: the signal's wait_timeout has no stage and would otherwise match it.
func TestSignalTimedOutIsDoneAndLeavesTheJoinAlone(t *testing.T) {
	g := generate(t, signalCode)
	r := upToSignal(t)
	r.call(`signal("zahlungseingang"`, "wf.signal", "allow")
	r.events = append(r.events, Event{Type: "wait_timeout", Mode: "signal", Signal: "zahlungseingang"})
	r.stage(`stage("danach"`)
	st := Fold(g, AgentView{Status: "running"}, r.events)
	if n := status(t, st, nSigWait, StatusDone); n.Message != "Frist abgelaufen, ohne Signal" {
		t.Errorf("message = %q", n.Message)
	}
	if n := status(t, st, nSigJoin, StatusDone); n.Message != "" {
		t.Errorf("the join took the signal's timeout: %+v", n)
	}
	golden(t, "signal_timed_out", st)
}

// The reverse: a join's timeout is not taken by a signal wait.
func TestJoinTimeoutDoesNotTouchASignalWait(t *testing.T) {
	g := generate(t, signalCode)
	r := newRun(t, signalCode, "run-1")
	r.stage(`stage("rechnung"`)
	r.call(`agent("anschreiben"`, "wf.spawn", "allow")
	r.add(Event{Type: "agent_started", Keyed: true, Name: "anschreiben"})
	r.call(`all([`, "wf.wait", "allow")
	r.events = append(r.events, Event{Type: "wait_timeout", Mode: "all", Stage: "rechnung"})
	r.call(`signal("zahlungseingang"`, "wf.signal", "suspended")
	st := Fold(g, AgentView{Status: "waiting"}, r.events)
	if n := status(t, st, nSigJoin, StatusError); n.Message != "Frist abgelaufen" {
		t.Errorf("join = %+v", n)
	}
	status(t, st, nSigWait, StatusRunning)
}

func TestCoverageOfASignalWait(t *testing.T) {
	g := generate(t, signalCode)
	cs := callsIn(t, signalCode, `stage("rechnung"`, `signal("zahlungseingang"`, `stage("danach"`)
	st := Coverage(g, []scenario.Result{completed(cs), completed(cs)}, []string{"bezahlt", "offen"})
	n := st.Nodes[nSigWait]
	if n.Status != StatusDone || n.Badge != "2×" {
		t.Errorf("signal wait = %+v, want done 2×", n)
	}
}

// A branch event names a when() by its position in the code the instance ran
// then, so the ones from before a migration say nothing about the new diagram;
// call events are keyed by (seq, index) and are left alone.
func TestSinceMigrationDropsOldBranchEventsOnly(t *testing.T) {
	evs := []Event{
		{Type: "call", Seq: 3, Index: 0},
		{Type: "branch", Sites: [][2]int{{2, 9}}},
		{Type: "migrated"},
		{Type: "branch", Sites: [][2]int{{4, 9}}},
	}
	got := sinceMigration(evs)
	if len(got) != 3 || got[0].Type != "call" || got[1].Type != "migrated" || got[2].Sites[0][0] != 4 {
		t.Fatalf("got %+v", got)
	}
	if len(sinceMigration(evs[:2])) != 2 {
		t.Error("a feed without a migration was cut")
	}
}
