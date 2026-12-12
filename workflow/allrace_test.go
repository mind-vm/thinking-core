package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/internal/pgtest"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// all() starts both children, waits once, and hands back their answers in the
// order the script listed them, whichever finished first.
func TestAllRace_AllReturnsBothInOrder(t *testing.T) {
	r := newChildRig(t, map[string][]string{
		"slow-m": {fakellm.Script(`answer("from-a")`)},
		"fast-m": {fakellm.Script(`answer("from-b")`)},
	}, nil)
	r.defineAgent("a", "slow-m")
	r.defineAgent("b", "fast-m")
	r.defineParent("wf", `
stage("fan out");
const rs = all([() => agent("a", "x"), () => agent("b", "y")]);
return rs;`, []string{"a", "b"})
	r.run()
	ag := r.startInstance("wf", `null`)
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if got.Output == nil || *got.Output != `["from-a","from-b"]` {
		t.Fatalf("output = %v", got.Output)
	}
	if n := countStep(r.stepTypes(ag.ID), "resume"); n != 1 {
		t.Fatalf("%d resumes, want one wait for both children", n)
	}
	if started := r.eventTypes(ag.ID, "agent_started"); len(started) != 2 || started[0]["stage"] != "fan out" {
		t.Fatalf("agent_started = %v", started)
	}
}

// One failed branch fails the all(), and the script can catch it. The error
// names the first failed branch in the order listed.
func TestAllRace_AllWithOneFailureThrowsAndCatchWorks(t *testing.T) {
	r := newChildRig(t, map[string][]string{
		"ok-m":   {fakellm.Script(`answer("fine")`)},
		"hang-m": {fakellm.Hang},
	}, nil)
	r.defineAgent("ok", "ok-m")
	r.defineAgent("hung", "hang-m")
	r.defineParent("wf", `
try {
  all([() => agent("ok", "x"), () => agent("hung", "y")]);
  return "no error";
} catch (e) {
  return "caught: " + e.message;
}`, []string{"ok", "hung"})
	r.run()
	ag := r.startInstance("wf", `null`)
	cs := r.waitChildren(ag.ID, 2)
	eventually(t, "the hung child to ask the model", wait, func() bool { return len(r.llm.Requests()) == 2 })
	var hung Agent
	for _, c := range cs {
		if c.DefinitionID == "hung" {
			hung = c
		}
	}
	// The parent must still wait while one branch has not ended.
	time.Sleep(200 * time.Millisecond)
	if got := r.agent(ag.ID); got.Status != StatusWaiting {
		t.Fatalf("parent is %s with a branch still running, want waiting", got.Status)
	}
	if err := r.eng.Kill(context.Background(), r.tenant.ID, hung.ID, true); err != nil {
		t.Fatal(err)
	}
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if got.Output == nil || !strings.Contains(*got.Output, `caught: agent(\"hung\") was killed`) {
		t.Fatalf("output = %v", got.Output)
	}
}

// race() returns the first child to end and kills the other in the same
// transaction that wakes the parent.
func TestAllRace_RaceReturnsFirstAndKillsTheLoser(t *testing.T) {
	r := newChildRig(t, map[string][]string{
		"win-m":  {fakellm.Script(`answer("winner")`)},
		"lose-m": {fakellm.Hang},
	}, nil)
	r.defineAgent("loser", "lose-m")
	r.defineAgent("winner", "win-m")
	r.defineParent("wf", `return race([() => agent("loser", "x"), () => agent("winner", "y")]);`, []string{"loser", "winner"})
	r.run()
	ag := r.startInstance("wf", `null`)
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if got.Output == nil || *got.Output != `{"index":1,"value":"winner"}` {
		t.Fatalf("output = %v", got.Output)
	}
	for _, c := range r.children(ag.ID) {
		if c.DefinitionID == "loser" && c.Status != StatusKilled {
			t.Fatalf("loser is %s, want killed", c.Status)
		}
	}
}

// A winner that failed makes race() throw: the first child to end counts even
// when it did not end well.
func TestAllRace_RaceThrowsWhenTheWinnerFailed(t *testing.T) {
	r := newChildRig(t, map[string][]string{"hang-m": {fakellm.Hang}, "hang2-m": {fakellm.Hang}}, nil)
	r.defineAgent("a", "hang-m")
	r.defineAgent("b", "hang2-m")
	r.defineParent("wf", `
try { return race([() => agent("a", "x"), () => agent("b", "y")]); }
catch (e) { return "caught: " + e.message; }`, []string{"a", "b"})
	r.run()
	ag := r.startInstance("wf", `null`)
	cs := r.waitChildren(ag.ID, 2)
	eventually(t, "both children to ask", wait, func() bool { return len(r.llm.Requests()) == 2 })
	if err := r.eng.Kill(context.Background(), r.tenant.ID, cs[0].ID, true); err != nil {
		t.Fatal(err)
	}
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if got.Output == nil || !strings.Contains(*got.Output, "caught: agent(") {
		t.Fatalf("output = %v", got.Output)
	}
	for _, c := range r.children(ag.ID) {
		if c.Status != StatusKilled {
			t.Fatalf("child %s is %s, want both killed (one by us, one as the loser)", c.DefinitionID, c.Status)
		}
	}
}

// With a timeout, a wait that outlasts it delivers timedOut, kills what was
// still running, and the script catches a WorkflowTimeout.
func TestAllRace_TimeoutDeliversTimedOutAndKillsPending(t *testing.T) {
	r := newChildRig(t, map[string][]string{"hang-m": {fakellm.Hang}}, nil)
	r.defineAgent("hung", "hang-m")
	r.defineParent("wf", `
try { all([() => agent("hung", "x")], { timeout: 400 }); return "no error"; }
catch (e) { return e.name; }`, []string{"hung"})
	r.run()
	ag := r.startInstance("wf", `null`)
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if got.Output == nil || *got.Output != `"WorkflowTimeout"` {
		t.Fatalf("output = %v", got.Output)
	}
	if c := r.children(ag.ID)[0]; c.Status != StatusKilled {
		t.Fatalf("child is %s, want killed", c.Status)
	}
	ev := r.eventTypes(ag.ID, "wait_timeout")
	if len(ev) != 1 || ev[0]["mode"] != "all" {
		t.Fatalf("wait_timeout events = %v", ev)
	}
}

// ms("...") is accepted as the timeout, and a bad one is refused before any
// child starts being waited for.
func TestAllRace_TimeoutOptionIsChecked(t *testing.T) {
	r := newChildRig(t, map[string][]string{"hang-m": {fakellm.Hang}}, nil)
	r.defineAgent("hung", "hang-m")
	r.defineParent("wf", `
try { race([() => agent("hung", "x")], { timeout: -5 }); return "no error"; }
catch (e) { return e.message; }`, []string{"hung"})
	r.run()
	ag := r.startInstance("wf", `null`)
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if got.Output == nil || !strings.Contains(*got.Output, "timeout must be between") {
		t.Fatalf("output = %v", got.Output)
	}
}

// waitingRig is a rig with no workers and a parent that waits at wait call
// (7, idx) for the children it is given, so a test decides who ends when.
type waitingRig struct {
	*rig
	parent string
}

func newWaitingRig(t *testing.T) *waitingRig {
	t.Helper()
	r := newRig(t, func(o *Options) { o.Workers = 0 })
	r.defineAgent("clerk", "m")
	r.defineParent("wf", `return agent("clerk", "go");`, []string{"clerk"})
	return &waitingRig{rig: r, parent: r.startInstance("wf", `null`).ID}
}

func (w *waitingRig) waitAt(idx int, p waitPayload) Agent {
	w.t.Helper()
	payload, _ := json.Marshal(p)
	cur := w.agent(w.parent)
	if _, err := w.pool.Exec(context.Background(), `UPDATE agents SET status = 'running', waiting_reason = NULL, suspension = NULL, pending_resume = NULL WHERE id = $1`, w.parent); err != nil {
		w.t.Fatal(err)
	}
	cur = w.agent(w.parent)
	err := w.eng.commitPhase(context.Background(), commitSpec{
		Agent: cur, From: StatusRunning, Phase: w.eng.store.BeginPhase(), Effects: &effectStage{}, Flush: true,
		Verdict: verdict{Action: actCommit, Status: StatusWaiting, Reason: ReasonAgents, Suspension: &sandbox.Suspension{
			Reason: sandbox.SuspendEvent, Payload: payload, Call: sandbox.CallRef{Seq: 7, Index: idx, Name: "wf.wait"}}},
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return w.agent(w.parent)
}

func (w *waitingRig) status(id string) Status { return w.agent(id).Status }

// The race is decided under the parent's lock at the commit that finds a child
// already ended, and the loser dies in that same call: nothing is left running
// for a parent that has moved on.
func TestAllRace_RaceCommitKillsLosersInTheWakingTransaction(t *testing.T) {
	w := newWaitingRig(t)
	loser := w.insertChild(w.parent, 7, 0, StatusRunning, "")
	winner := w.insertChild(w.parent, 7, 1, StatusCompleted, "first")
	got := w.waitAt(2, waitPayload{Mode: waitModeRace, Children: []string{loser, winner}})
	if got.Status != StatusRunning {
		t.Fatalf("parent is %s, want running (the wait was already decided)", got.Status)
	}
	if s := w.status(loser); s != StatusKilled {
		t.Fatalf("loser is %s after the waking commit, want killed in it", s)
	}
	var p pendingResume
	if err := json.Unmarshal(got.PendingResume, &p); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(p.Value), `"winner":1`) || !strings.Contains(string(p.Value), `"value":"first"`) {
		t.Fatalf("delivered %s", p.Value)
	}
}

// The same decision made by the child that ends later: its transaction wakes
// the waiting parent and kills the sibling.
func TestAllRace_ChildEndWakesRaceAndKillsSibling(t *testing.T) {
	w := newWaitingRig(t)
	a := w.insertChild(w.parent, 7, 0, StatusRunning, "")
	b := w.insertChild(w.parent, 7, 1, StatusRunning, "")
	if got := w.waitAt(2, waitPayload{Mode: waitModeRace, Children: []string{a, b}}); got.Status != StatusWaiting {
		t.Fatalf("parent is %s, want waiting", got.Status)
	}
	w.endChild(t, b, "completed")
	if got := w.agent(w.parent); got.Status != StatusRunning {
		t.Fatalf("parent is %s after a child ended, want running", got.Status)
	}
	if s := w.status(a); s != StatusKilled {
		t.Fatalf("sibling is %s, want killed", s)
	}
}

// endChild ends a child the way its commit does: parent first, then the child,
// then onEnded in the same transaction.
func (w *waitingRig) endChild(t *testing.T, id, status string) {
	t.Helper()
	ctx := context.Background()
	err := w.eng.withTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM agents WHERE id = $1 FOR UPDATE`, w.parent); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE agents SET status = $2, output = 'out-'||$1 WHERE id = $1`, id, status); err != nil {
			return err
		}
		return w.eng.onEnded(ctx, tx, id, false)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (w *waitingRig) wakes() int {
	n := 0
	for _, ev := range w.eventTypes(w.parent, "status") {
		if ev["from"] == string(StatusWaiting) && ev["to"] == string(StatusRunning) {
			n++
		}
	}
	return n
}

// Several children of one all() ending in the same instant wake the parent
// once, with every answer, and not once per child.
func TestAllRace_ConcurrentCompletionsWakeOnce(t *testing.T) {
	const n = 8
	w := newWaitingRig(t)
	ids := make([]string, n)
	for i := range ids {
		ids[i] = w.insertChild(w.parent, 7, i, StatusRunning, "")
	}
	if got := w.waitAt(2, waitPayload{Mode: waitModeAll, Children: ids}); got.Status != StatusWaiting {
		t.Fatalf("parent is %s, want waiting", got.Status)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			w.endChild(t, id, "completed")
		}()
	}
	close(start)
	wg.Wait()
	if got := w.wakes(); got != 1 {
		t.Fatalf("%d wake-ups for one all(), want exactly 1", got)
	}
	got := w.agent(w.parent)
	if got.Status != StatusRunning {
		t.Fatalf("parent is %s", got.Status)
	}
	var p pendingResume
	if err := json.Unmarshal(got.PendingResume, &p); err != nil {
		t.Fatal(err)
	}
	if c := strings.Count(string(p.Value), `"ok":true`); c != n {
		t.Fatalf("delivered %d answers, want %d: %s", c, n, p.Value)
	}
}

func (w *waitingRig) fireDeadline(idx int) error {
	wk := &WaitDeadlineWorker{e: w.eng}
	return wk.Work(context.Background(), &river.Job[WaitDeadlineArgs]{Args: WaitDeadlineArgs{AgentID: w.parent, Seq: 7, Index: idx}})
}

// The deadline of a wait that was woken long ago does nothing, whether the
// instance has moved on to nothing or to a second wait of its own.
func TestAllRace_DeadlineAfterWakeIsANoOp(t *testing.T) {
	w := newWaitingRig(t)
	a := w.insertChild(w.parent, 7, 0, StatusRunning, "")
	if got := w.waitAt(2, waitPayload{Mode: waitModeAll, Children: []string{a}, TimeoutMs: 60000}); got.Status != StatusWaiting {
		t.Fatalf("parent is %s", got.Status)
	}
	// The deadline job was scheduled by that commit.
	if n := w.count(`SELECT count(*) FROM river_job WHERE kind = 'wait_deadline' AND args->>'agent_id' = $1`, w.parent); n != 1 {
		t.Fatalf("%d deadline jobs, want 1", n)
	}
	w.endChild(t, a, "completed")
	woken := w.agent(w.parent)

	if err := w.fireDeadline(2); err != nil {
		t.Fatal(err)
	}
	after := w.agent(w.parent)
	if after.Version != woken.Version || after.Status != StatusRunning || strings.Contains(string(after.PendingResume), `"timedOut":true`) {
		t.Fatalf("a deadline after the wake changed the instance: %+v", after)
	}

	// The instance now waits for something else at another call. The old
	// deadline must not end that wait.
	b := w.insertChild(w.parent, 7, 5, StatusRunning, "")
	if got := w.waitAt(6, waitPayload{Mode: waitModeAll, Children: []string{b}}); got.Status != StatusWaiting {
		t.Fatalf("parent is %s", got.Status)
	}
	if err := w.fireDeadline(2); err != nil {
		t.Fatal(err)
	}
	if got := w.agent(w.parent); got.Status != StatusWaiting || w.status(b) != StatusRunning {
		t.Fatalf("a stale deadline ended a later wait: parent %s, child %s", got.Status, w.status(b))
	}
}

// A deadline at an open wait ends it: the pending children are killed and the
// delivery says timedOut; the finished ones keep their answers.
func TestAllRace_DeadlineEndsAnOpenWait(t *testing.T) {
	w := newWaitingRig(t)
	done := w.insertChild(w.parent, 7, 0, StatusCompleted, "kept")
	slow := w.insertChild(w.parent, 7, 1, StatusRunning, "")
	// done has ended already, so an all() over both is still open.
	if got := w.waitAt(2, waitPayload{Mode: waitModeAll, Children: []string{done, slow}, TimeoutMs: 60000}); got.Status != StatusWaiting {
		t.Fatalf("parent is %s", got.Status)
	}
	if err := w.fireDeadline(2); err != nil {
		t.Fatal(err)
	}
	got := w.agent(w.parent)
	if got.Status != StatusRunning || !strings.Contains(string(got.PendingResume), `"timedOut":true`) || !strings.Contains(string(got.PendingResume), `kept`) {
		t.Fatalf("after the deadline: %s %s", got.Status, got.PendingResume)
	}
	if s := w.status(slow); s != StatusKilled {
		t.Fatalf("pending child is %s, want killed", s)
	}
	if n := len(w.eventTypes(w.parent, "wait_timeout")); n != 1 {
		t.Fatalf("%d wait_timeout events", n)
	}
	if w.wakes() != 1 {
		t.Fatalf("%d wake-ups, want 1 (killing the children must not wake the parent again)", w.wakes())
	}
}

// A simulation has no children yet, so a workflow that fans out must end as a
// gap (a failed run that says why) and never wait for agents nobody starts.
// PR7a's simulated children and PR9's docs replace this expectation.
func TestAllRace_SimulationFailsClosed(t *testing.T) {
	for _, call := range []string{`all([() => agent("clerk", "x")])`, `race([() => agent("clerk", "x"), () => agent("clerk", "y")])`} {
		sc, err := scenario.Parse([]byte(`
name: fan-out
definition:
  id: fan
  kind: workflow
  agents: [clerk]
  code: |
    return ` + call + `;
input: null
expect:
  status: failed
  allow_gaps: true
`))
		if err != nil {
			t.Fatal(err)
		}
		r := newSimRig(t)
		done := make(chan scenario.Result, 1)
		go func() { done <- r.one(sc, draftOf(t, sc), "") }()
		select {
		case res := <-done:
			if res.Status == scenario.StatusCompleted || len(res.Gaps) == 0 {
				t.Fatalf("%s: status %s gaps %+v failure %q, want a gap and no completion", call, res.Status, res.Gaps, res.Failure)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: the simulation hung", call)
		}
	}
}

// Rerun cost: a script that makes 200 cached calls and then waits for ten
// agents in turn is rerun from the top at every wait. The handler must run
// 200 times in all (the cache replays the rest), and the log shows what the
// replay costs against the same script with no cached calls.
func TestAllRace_RerunCost(t *testing.T) {
	run := func(cached int) (time.Duration, int64) {
		count, calls := fakellm.CountingPack("count", sandbox.Read)
		replies := make([]string, 10)
		for i := range replies {
			replies[i] = fakellm.Script(`answer("1")`)
		}
		srv := fakellm.NewByModel(t, map[string][]string{"clerk-m": replies})
		r := rigOn(t, pgtest.New(t), srv, func(o *Options) { o.Capabilities = map[string]agentloop.Capability{"count": count} })
		r.defineAgent("clerk", "clerk-m")
		r.defineParent("wf", fmt.Sprintf(`
for (let i = 0; i < %d; i++) { count("c" + i); }
const out = [];
for (let k = 0; k < 10; k++) { out.push(agent("clerk", "go " + k)); }
return out.length;`, cached), []string{"clerk"}, "count")
		r.run()
		begin := time.Now()
		ag := r.startInstance("wf", `null`)
		got := r.waitStatus(ag.ID, StatusCompleted, 2*time.Minute)
		if got.Output == nil || *got.Output != "10" {
			t.Fatalf("output = %v", got.Output)
		}
		return time.Since(begin), calls.Load()
	}
	base, _ := run(0)
	total, n := run(200)
	if n != 200 {
		t.Fatalf("handler ran %d times over 10 reruns, want 200 (the cache replays the rest)", n)
	}
	t.Logf("RERUN COST: 10 waits, 0 cached calls: %v; 200 cached calls: %v; extra per resume: %v", base, total, (total-base)/10)
}
