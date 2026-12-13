package workflow

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/riverqueue/river"

	"github.com/mind-vm/thinking-core/workflow/flowstate"
)

func (m *migRig) migrate(id string, from, to int, dry bool, instances ...string) []MigrationResult {
	m.t.Helper()
	res, err := m.eng.MigrateInstances(context.Background(), m.tenant.ID, MigrationSpec{
		Definition: id, From: from, To: to, Instances: instances, DryRun: dry, By: Actor{Name: "ops", Admin: true},
	})
	if err != nil {
		m.t.Fatal(err)
	}
	return res
}

func (m *migRig) migrateOne(ag Agent, from, to int) MigrationResult {
	m.t.Helper()
	res := m.migrate(ag.DefinitionID, from, to, false, ag.ID)
	if len(res) != 1 || res[0].InstanceID != ag.ID {
		m.t.Fatalf("migrate = %+v, want one result for %s", res, ag.ID)
	}
	return res[0]
}

// snapshot is what a migration that did nothing must leave as it was.
func (m *migRig) snapshot(ag Agent) [6]string {
	m.t.Helper()
	a := m.agent(ag.ID)
	var steps string
	if err := m.pool.QueryRow(context.Background(),
		`SELECT coalesce(string_agg(md5(content || tool_args::text), ',' ORDER BY seq), '') FROM steps WHERE session_id = $1`, ag.ID).Scan(&steps); err != nil {
		m.t.Fatal(err)
	}
	return [6]string{
		steps,
		string(rune('0' + a.DefinitionVersion)),
		string(rune('0' + a.RunVersion)),
		strings.Repeat("v", int(a.Version)),
		string(rune('0' + m.count(`SELECT count(*) FROM events WHERE agent_id = $1`, ag.ID))),
		string(rune('0' + m.count(`SELECT count(*) FROM pack_calls WHERE session_id = $1`, ag.ID))),
	}
}

const migV1 = `count("a");
const paid = signal("paid");
return { paid, v: version() };`

// The point of the whole feature: an instance that waits for a signal is moved
// onto a version that does more after the wait, the signal arrives, and it
// finishes with the new version's behaviour without repeating what it did.
func TestMigrateApply_WaitingOnASignalCompletesWithTheNewVersion(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", migV1)
	m.run()
	ag := m.waiting("wf", StatusWaiting)
	steps := len(m.steps(ag.ID))
	m.define("wf", `count("a");
const paid = signal("paid");
count("after");
return { paid, v: version(), extra: true };`)

	got := m.migrateOne(ag, 1, 2)
	if got.Outcome != MigrationMigrated {
		t.Fatalf("outcome = %s (%s)", got.Outcome, got.Reason)
	}
	moved := m.agent(ag.ID)
	if moved.DefinitionVersion != 2 || moved.RunVersion != 1 || moved.Status != StatusWaiting {
		t.Fatalf("definition %d run %d status %s, want 2, 1, waiting", moved.DefinitionVersion, moved.RunVersion, moved.Status)
	}
	if moved.Version <= ag.Version || got.Version != moved.Version {
		t.Errorf("row version %d -> %d, result says %d: the fence must move", ag.Version, moved.Version, got.Version)
	}
	if len(m.steps(ag.ID)) != steps {
		t.Errorf("%d steps, want the same %d: a migration rewrites, it appends nothing", len(m.steps(ag.ID)), steps)
	}
	var script, userScript string
	for _, s := range m.steps(ag.ID) {
		switch s.StepType {
		case "execute_js":
			script = s.Content
		case "user":
			var a struct{ Script string }
			_ = json.Unmarshal(s.ToolArgs, &a)
			userScript = a.Script
		}
	}
	if !strings.Contains(script, `count("after")`) || script != userScript {
		t.Fatalf("stored script %q / user step %q: both must hold version 2's", script, userScript)
	}
	evs := m.eventTypes(ag.ID, "migrated")
	if len(evs) != 1 || evs[0]["from"] != float64(1) || evs[0]["to"] != float64(2) || evs[0]["by"] != "ops" ||
		evs[0]["code_hash"] != CodeHash(m.definition("wf", 2).Code) || evs[0]["from_code_hash"] != CodeHash(migV1) {
		t.Fatalf("migrated events = %v", evs)
	}

	m.mustSend(ag.ID, "paid", `{"amount":5}`)
	done := m.waitStatus(ag.ID, StatusCompleted, wait)
	if m.outputOf(done) != `{"paid":{"amount":5},"v":1,"extra":true}` {
		t.Fatalf("output = %s: want version 2's shape, and version() still 1 for this run", m.outputOf(done))
	}
	if m.counter.Load() != 2 {
		t.Fatalf("handler ran %d times, want 2: a once, after once, a never again", m.counter.Load())
	}
}

// A dry run, a plan of an instance that cannot move and a refused one change
// nothing: not the log, not the row, not the feed.
func TestMigrateApply_DryRunAndDivergentWriteNothing(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", migV1)
	m.run()
	ag := m.waiting("wf", StatusWaiting)
	m.define("wf", migV1+"\n// ok")
	m.define("wf", `count("a"); count("new"); const paid = signal("paid"); return paid;`)
	before := m.snapshot(ag)

	if res := m.migrate("wf", 1, 2, true); len(res) != 1 || res[0].Outcome != MigrationMigratable {
		t.Fatalf("dry run = %+v", res)
	}
	if res := m.migrate("wf", 1, 3, false); len(res) != 1 || res[0].Outcome != MigrationDivergent {
		t.Fatalf("divergent = %+v", res)
	}
	if after := m.snapshot(ag); after != before {
		t.Fatalf("the instance changed:\n%v\n%v", before, after)
	}
	if n := len(m.eventTypes(ag.ID, "migrated")); n != 0 {
		t.Fatalf("%d migrated events", n)
	}
	// Only the tenant's own token may rewrite.
	if _, err := m.eng.MigrateInstances(context.Background(), m.tenant.ID, MigrationSpec{Definition: "wf", From: 1, To: 2, By: Actor{Name: "x", Roles: []string{"approver"}}}); err == nil {
		t.Fatal("a principal migrated")
	}
}

// The instance moves on between the proof and the apply. The proof was about
// a row that is no more; whatever made it move may have changed what the new
// code would do.
func TestMigrateApply_FenceRefusesAnInstanceThatMovedSinceThePlan(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", migV1)
	m.run()
	ag := m.waiting("wf", StatusWaiting)
	m.define("wf", migV1+"\n// v2")
	before := m.snapshot(ag)

	m.eng.hooks.beforeMigrate = func(ctx context.Context, id string) {
		// Back where it was, but not the row the plan saw.
		if err := m.eng.Pause(ctx, m.tenant.ID, id); err != nil {
			t.Error(err)
		}
		if err := m.eng.Resume(ctx, m.tenant.ID, id, ""); err != nil {
			t.Error(err)
		}
	}
	got := m.migrateOne(ag, 1, 2)
	if got.Outcome != MigrationSkipped || !strings.Contains(got.Reason, "moved on since the dry run") {
		t.Fatalf("result = %+v", got)
	}
	m.eng.hooks.beforeMigrate = nil
	if a := m.agent(ag.ID); a.DefinitionVersion != 1 {
		t.Fatalf("the instance was moved to %d anyway", a.DefinitionVersion)
	}
	if after := m.snapshot(ag); after[0] != before[0] || after[1] != before[1] {
		t.Fatalf("the log or version changed: %v -> %v", before, after)
	}
	// Asked again with a fresh plan, it moves.
	if got := m.migrateOne(ag, 1, 2); got.Outcome != MigrationMigrated {
		t.Fatalf("second try = %+v", got)
	}
}

// The row version is not all that can change under a proof. A record the
// instance's calls are answered from is gone; the plan said yes, the proof
// inside the apply says no.
func TestMigrateApply_ProofIsRunAgainInsideTheApply(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", migV1)
	m.run()
	ag := m.waiting("wf", StatusWaiting)
	m.define("wf", migV1+"\n// v2")
	before := m.snapshot(ag)

	m.eng.hooks.beforeMigrate = func(ctx context.Context, id string) {
		if _, err := m.pool.Exec(ctx, `DELETE FROM pack_calls WHERE session_id = $1 AND call_index = 0`, id); err != nil {
			t.Error(err)
		}
	}
	got := m.migrateOne(ag, 1, 2)
	if got.Outcome != MigrationDivergent || got.At == nil || got.At.Index != 0 {
		t.Fatalf("result = %+v (%s), want divergent at call #0", got, got.Reason)
	}
	m.eng.hooks.beforeMigrate = nil
	if after := m.snapshot(ag); after[0] != before[0] || after[1] != before[1] || after[3] != before[3] {
		t.Fatalf("the instance changed: %v -> %v", before, after)
	}
}

// What the diagram shows is the new version's: the instance is placed on the
// nodes of version 2 although every call moved down two lines.
func TestMigrateApply_FlowStateIsPlacedOnTheNewDiagram(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", `count("a");
const paid = signal("paid");
return paid;`)
	m.run()
	ag := m.waiting("wf", StatusWaiting)
	v2 := m.define("wf", `// two lines
// added on top
count("a");
const paid = signal("paid");
count("after");
return paid;`)

	statuses := func() map[string]string {
		st := m.flowEdges(ag)
		out := map[string]string{}
		for id, n := range st.Nodes {
			if n.Status != "" && n.Status != flowstate.StatusIdle {
				out[id] = n.Status
			}
		}
		if st.CodeHash == "" {
			t.Fatal("no code hash")
		}
		return out
	}
	if st := m.flowEdges(ag); st.CodeHash != CodeHash(`count("a");
const paid = signal("paid");
return paid;`) {
		t.Fatalf("before: code hash %s", st.CodeHash)
	}
	m.migrateOne(ag, 1, 2)
	st := m.flowEdges(ag)
	if st.CodeHash != v2.CodeHash {
		t.Fatalf("code hash %s, want version 2's %s", st.CodeHash, v2.CodeHash)
	}
	got := statuses()
	var done, running int
	for id, s := range got {
		switch s {
		case flowstate.StatusDone:
			done++
			if !strings.Contains(id, "count") {
				t.Errorf("node %s is done, want the count call", id)
			}
		case flowstate.StatusRunning:
			running++
			if !strings.Contains(id, "wait") && !strings.Contains(id, "signal") {
				t.Errorf("node %s is running, want the signal wait", id)
			}
			if !strings.Contains(st.Nodes[id].Message, "paid") {
				t.Errorf("running node message %q", st.Nodes[id].Message)
			}
		}
	}
	if done != 1 || running != 1 || len(got) != 2 {
		t.Fatalf("states %v, want the count done and the signal wait running and nothing else", got)
	}
	// The nodes the calls of the finished run end up on are the same ones.
	m.mustSend(ag.ID, "paid", `{}`)
	m.waitStatus(ag.ID, StatusCompleted, wait)
	end := statuses()
	if len(end) != 4 {
		t.Fatalf("after the run: %v, want both counts, the wait and the end done", end)
	}
	for id, s := range end {
		if s != flowstate.StatusDone {
			t.Errorf("node %s is %s after the run", id, s)
		}
	}
}

// A when() before the wait is written again at its new position, and the old
// position's events no longer place anything.
func TestMigrateApply_BranchesAreWrittenAgainInTheNewPositions(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", `let y = 0;
if (when("big", input.n > 1)) { y = 1 }
const paid = signal("paid");
return { y, paid };`)
	m.run()
	ag := m.waitingOn("wf", `{"n":5}`, StatusWaiting)
	m.define("wf", `// shifted
// twice
let y = 0;
if (when("big", input.n > 1)) { y = 1 }
const paid = signal("paid");
return { y, paid };`)
	m.migrateOne(ag, 1, 2)
	evs := m.branchEvents(ag.ID)
	if len(evs) != 2 || evs[0]["line"] != float64(2) || evs[1]["line"] != float64(4) || evs[1]["value"] != true {
		t.Fatalf("branch events = %v, want the old one at line 2 and the same outcome again at line 4", evs)
	}
	if n := m.count(`SELECT count(*) FROM branch_accounts WHERE agent_id = $1 AND line = 2`, ag.ID); n != 0 {
		t.Errorf("%d accounts left at the old position", n)
	}
	// A later commit does not report it a third time.
	m.mustSend(ag.ID, "paid", `{}`)
	m.waitStatus(ag.ID, StatusCompleted, wait)
	if n := len(m.branchEvents(ag.ID)); n != 2 {
		t.Errorf("%d branch events after the run, want 2", n)
	}
}

// An instance waiting for a person is moved and the approval, which kept the
// text it was asked in, is still the one that decides.
func TestMigrateApply_OpenApprovalIsStillDecidable(t *testing.T) {
	m := newMigRig(t)
	m.define("pay", approveFlow)
	m.run()
	ag := m.waitingOn("pay", `{"id":"inv-7"}`, StatusWaiting)
	ap := m.onlyApproval("pending")
	m.define("pay", approveFlow+"\n// reworded below only")
	if got := m.migrateOne(ag, 1, 2); got.Outcome != MigrationMigrated {
		t.Fatalf("migrate = %+v", got)
	}
	if now := m.onlyApproval("pending"); now.ID != ap.ID {
		t.Fatalf("approval %s became %s", ap.ID, now.ID)
	}
	if err := m.decide(ap.ID, true, Actor{Name: "fiona", Roles: []string{"finance"}}); err != nil {
		t.Fatal(err)
	}
	done := m.waitStatus(ag.ID, StatusCompleted, wait)
	if m.outputOf(done) != `{"ok":true,"path":"paid"}` {
		t.Fatalf("output = %s", m.outputOf(done))
	}
	if m.count(`SELECT count(*) FROM approvals WHERE agent_id = $1`, ag.ID) != 1 {
		t.Error("the migration asked again")
	}
}

// The deadline job of a wait is keyed by the call, which a migration does not
// move: it fires and delivers the timeout to the new script.
func TestMigrateApply_DeadlineStillFires(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", `count("a"); const p = signal("go", {timeout: ms("1h")}); return {p};`)
	m.run()
	ag := m.waiting("wf", StatusWaiting)
	jobs := func() int {
		return m.count(`SELECT count(*) FROM river_job WHERE kind = 'wait_deadline' AND args->>'agent_id' = $1`, ag.ID)
	}
	if jobs() != 1 {
		t.Fatalf("%d deadline jobs before the migration", jobs())
	}
	m.define("wf", `count("a"); const p = signal("go", {timeout: ms("1h")}); count("after"); return {p, v2: true};`)
	if got := m.migrateOne(ag, 1, 2); got.Outcome != MigrationMigrated {
		t.Fatalf("migrate = %+v", got)
	}
	if jobs() != 1 {
		t.Fatalf("%d deadline jobs after", jobs())
	}
	call := m.agent(ag.ID).Suspension.Call
	w := &WaitDeadlineWorker{e: m.eng}
	if err := w.Work(context.Background(), &river.Job[WaitDeadlineArgs]{Args: WaitDeadlineArgs{AgentID: ag.ID, Seq: call.Seq, Index: call.Index}}); err != nil {
		t.Fatal(err)
	}
	done := m.waitStatus(ag.ID, StatusCompleted, wait)
	if m.outputOf(done) != `{"p":null,"v2":true}` || m.counter.Load() != 2 {
		t.Fatalf("output %s, handler runs %d", m.outputOf(done), m.counter.Load())
	}
}

// A sleeping instance and a paused one are moved as well, and the paused one
// stays paused.
func TestMigrateApply_SleepingAndPausedKeepTheirStatus(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", `count("a"); sleep(ms("1h")); return 1;`)
	m.run()
	sleeper := m.waiting("wf", StatusSleeping)
	m.define("wf", `count("a"); sleep(ms("1h")); return 2;`)
	if got := m.migrateOne(sleeper, 1, 2); got.Outcome != MigrationMigrated {
		t.Fatalf("sleeping: %+v", got)
	}
	if a := m.agent(sleeper.ID); a.Status != StatusSleeping || a.DefinitionVersion != 2 || a.WakeAt == nil {
		t.Fatalf("after: %s v%d wake %v", a.Status, a.DefinitionVersion, a.WakeAt)
	}

	m.define("p", migV1)
	paused := m.waiting("p", StatusWaiting)
	if err := m.eng.Pause(context.Background(), m.tenant.ID, paused.ID); err != nil {
		t.Fatal(err)
	}
	m.define("p", migV1+"\n// 2")
	if got := m.migrateOne(m.agent(paused.ID), 1, 2); got.Outcome != MigrationMigrated {
		t.Fatalf("paused: %+v", got)
	}
	if a := m.agent(paused.ID); a.Status != StatusPaused || a.DefinitionVersion != 2 {
		t.Fatalf("paused after: %s v%d", a.Status, a.DefinitionVersion)
	}
}

// Without a list the live instances of the version are considered; a result
// is one per instance and the ones that cannot move say why.
func TestMigrateApply_FleetMixesOutcomes(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", migV1)
	m.run()
	a := m.waiting("wf", StatusWaiting)
	b := m.waiting("wf", StatusWaiting)
	m.define("wf", migV1+"\n// 2")
	if _, err := m.pool.Exec(context.Background(), `UPDATE agents SET pending_resume = '{"kind":"delivered"}'::json, status = 'paused' WHERE id = $1`, b.ID); err != nil {
		t.Fatal(err)
	}
	res := m.migrate("wf", 1, 2, false)
	got := map[string]string{}
	for _, r := range res {
		got[r.InstanceID] = r.Outcome
	}
	if len(res) != 2 || got[a.ID] != MigrationMigrated || got[b.ID] != MigrationSkipped {
		t.Fatalf("results = %+v", res)
	}
	// Idempotent: nothing is left to move.
	if res := m.migrate("wf", 1, 2, false); len(res) != 1 || res[0].Outcome != MigrationSkipped {
		t.Fatalf("again = %+v", res)
	}
}
