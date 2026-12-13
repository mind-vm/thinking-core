package workflow

import (
	"context"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/flowstate"
)

// A branch whose arms are plain code, between two gated calls: nothing but the
// when() says which arm the run took.
const pureBranchFlow = `
stage("ask");
let y;
if (when("big", input.n > 1)) { y = 1 } else { y = 2 }
const ok = approve("finance", { invoice: input.id });
return { y, ok };`

const (
	bigEdge  = "ask/branch:big#when:big->ask/approval:finance"
	elseEdge = "ask/branch:big#else->ask/approval:finance"
)

func (r *rig) branchEvents(id string) []map[string]any { return r.eventTypes(id, "branch") }

func (r *rig) flowEdges(ag Agent) flowstate.State {
	r.t.Helper()
	st, err := r.eng.FlowState(context.Background(), r.tenant.ID, ag.ID)
	if err != nil {
		r.t.Fatal(err)
	}
	return st
}

// The fold follows the arm the script saw, live and after the run, and the
// event is written once although the script ran again after the wait.
func TestBranchFeed_PureCodeArmLiveAndAfter(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("pay", pureBranchFlow)
	r.run()
	ag := r.startInstance("pay", `{"id":"inv-7","n":5}`)
	ap := r.waitApproval("pending")
	r.waitStatus(ag.ID, StatusWaiting, wait)

	evs := r.branchEvents(ag.ID)
	if len(evs) != 1 || evs[0]["value"] != true || evs[0]["label"] != "big" || evs[0]["run_id"] == "" || evs[0]["line"].(float64) != 4 {
		t.Fatalf("branch events = %v", evs)
	}
	st := r.flowEdges(ag)
	if st.Nodes["ask/branch:big"].Status != flowstate.StatusDone {
		t.Errorf("branch = %+v", st.Nodes["ask/branch:big"])
	}
	if st.Edges[bigEdge] == "" || st.Edges[elseEdge] != "" {
		t.Errorf("live edges = %v, want only the true arm", st.Edges)
	}

	if err := r.decide(ap.ID, true, Actor{Name: "fiona", Roles: []string{"finance"}}); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(ag.ID, StatusCompleted, wait)
	if n := len(r.branchEvents(ag.ID)); n != 1 {
		t.Errorf("%d branch events after the rerun, want 1: %v", n, r.branchEvents(ag.ID))
	}
	if n := r.count(`SELECT count(*) FROM branch_accounts WHERE agent_id = $1`, ag.ID); n != 1 {
		t.Errorf("%d branch_accounts rows, want 1", n)
	}
	st = r.flowEdges(ag)
	if st.Edges[bigEdge] != flowstate.EdgeDone || st.Edges[elseEdge] != "" {
		t.Errorf("edges after = %v, want only the true arm done", st.Edges)
	}

	// when() is not gated: the calls around it keep the indexes they had
	// before the log existed (stage 0, approve 1), or every recorded run's
	// call cache would be keyed wrong.
	for id := range keyed(r.callEvents(ag.ID)) {
		if id[1] > 1 {
			t.Errorf("call %v: a when() took a call index", id)
		}
	}
	// A feed written before branch events existed is read by guessing, which
	// cannot tell two plain-code arms apart.
	if _, err := r.pool.Exec(context.Background(), `DELETE FROM events WHERE agent_id = $1 AND type = 'branch'`, ag.ID); err != nil {
		t.Fatal(err)
	}
	if st := r.flowEdges(ag); st.Edges[bigEdge] != "" || st.Edges[elseEdge] != "" {
		t.Errorf("old feed edges = %v, want neither arm guessed", st.Edges)
	}

	// The other value takes the other arm.
	ag2 := r.startInstance("pay", `{"id":"inv-8","n":0}`)
	r.waitStatus(ag2.ID, StatusWaiting, wait)
	if st := r.flowEdges(ag2); st.Edges[elseEdge] == "" || st.Edges[bigEdge] != "" {
		t.Errorf("edges = %v, want only the else arm", st.Edges)
	}
}

// A when() a loop evaluates with both values keeps both arms open, one row per
// value however many turns there were.
func TestBranchFeed_LoopWithBothValues(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("loop", `
let y = 0;
for (const n of [1, 2, 3, 4]) {
  if (when("odd", n % 2 === 1)) { y += 1 } else { y += 2 }
}
stage("after");
return y;`)
	r.run()
	ag := r.startInstance("loop", `{}`)
	r.waitStatus(ag.ID, StatusCompleted, wait)
	if n := len(r.branchEvents(ag.ID)); n != 2 {
		t.Fatalf("%d branch events, want one per value: %v", n, r.branchEvents(ag.ID))
	}
	if n := r.count(`SELECT count(*) FROM branch_accounts WHERE agent_id = $1`, ag.ID); n != 2 {
		t.Errorf("%d rows, want 2", n)
	}
	st := r.flowEdges(ag)
	for id, s := range st.Edges {
		if strings.Contains(id, "/branch:odd#") && s != flowstate.EdgeDone {
			t.Errorf("edge %s = %s, want done: both arms were taken", id, s)
		}
	}
}

// A phase that did not commit writes no branch, and its retry records it once.
func TestBranchFeed_FencedPhaseWritesNoneThenRetryOnce(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("pay", pureBranchFlow)
	ag := r.startInstance("pay", `{"id":"inv-7","n":5}`)
	ctx := context.Background()
	r.eng.hooks.beforeCommit = func(ctx context.Context, id string) {
		r.eng.hooks.beforeCommit = nil
		if _, err := r.pool.Exec(ctx, `UPDATE agents SET epoch = epoch + 1, version = version + 1 WHERE id = $1`, id); err != nil {
			t.Error(err)
		}
	}
	if out, err := r.eng.runPhase(ctx, nil, ag.ID, false); err != nil || out != outFenced {
		t.Fatalf("phase = %v, %v; want outFenced", out, err)
	}
	if n := len(r.branchEvents(ag.ID)) + r.count(`SELECT count(*) FROM branch_accounts WHERE agent_id = $1`, ag.ID); n != 0 {
		t.Fatalf("a fenced phase wrote %d branch rows or events", n)
	}
	r.run()
	r.waitApproval("pending")
	if n := len(r.branchEvents(ag.ID)); n != 1 {
		t.Errorf("%d branch events after the retry, want 1", n)
	}
}

// The status-only terminal path writes the branches like it writes the calls.
func TestBranchFeed_TerminalDroppedPhaseWritesItsBranches(t *testing.T) {
	r := newRig(t, nil)
	code := `if (when("x", input.n > 1)) { input.a = 1 } return 1;`
	r.defineWorkflow("w", code)
	ag := r.startInstance("w", `{}`)
	ctx := context.Background()
	cur, err := loadAgent(ctx, r.pool, ag.ID)
	if err != nil {
		t.Fatal(err)
	}
	stage := &effectStage{}
	stage.branches = []branchHit{{line: 2, col: 5, label: "x", value: true}}
	err = r.eng.commitPhase(ctx, commitSpec{
		Agent: cur, From: StatusRunning, Phase: r.eng.store.BeginPhase(), Effects: stage,
		Verdict: verdict{Action: actStatusOnly, Status: StatusFailed, Failure: "timed out"},
		Calls:   newCallFeed(), Code: code, CallsOnly: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(r.branchEvents(ag.ID)); n != 1 {
		t.Fatalf("%d branch events, want 1", n)
	}
}

// An agent's script is on no diagram, so it keeps no branch log.
func TestBranchFeed_AgentInstancesWriteNone(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	if err := r.eng.writeBranches(ctx, nil, commitSpec{Effects: &effectStage{branches: []branchHit{{line: 2, col: 1, value: true}}}}, "r"); err != nil {
		t.Fatalf("without a call feed: %v", err)
	}
}
