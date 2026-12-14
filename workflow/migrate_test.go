package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

// migRig is a rig whose workflows can call count(), a Write that counts its
// real runs, so that "nothing reaches the world" is a number.
type migRig struct {
	*rig
	counter *atomic.Int64
}

func newMigRig(t *testing.T) *migRig {
	cp, counter := fakellm.CountingPack("count", sandbox.Write)
	r := newRig(t, func(o *Options) { o.Capabilities = map[string]agentloop.Capability{"count": cp} })
	return &migRig{rig: r, counter: counter}
}

// waiting starts version v of def and returns the instance once it is stopped
// at its wait.
func (m *migRig) waiting(def string, status Status) Agent {
	m.t.Helper()
	return m.waitingOn(def, `null`, status)
}

func (m *migRig) waitingOn(def, input string, status Status) Agent {
	m.t.Helper()
	ag := m.startInstance(def, input)
	return m.waitStatus(ag.ID, status, wait)
}

func (m *migRig) define(id, code string) Definition {
	m.t.Helper()
	return m.defineWF(id, code, func(d *Definition) { d.Packs = []string{"count"} })
}

func (m *migRig) plan(id string, from, to int, instances ...string) []MigrationResult {
	m.t.Helper()
	res, err := m.eng.PlanMigration(context.Background(), m.tenant.ID, MigrationSpec{
		Definition: id, From: from, To: to, Instances: instances, DryRun: true, By: Actor{Name: "t", Admin: true},
	})
	if err != nil {
		m.t.Fatal(err)
	}
	return res
}

func (m *migRig) planOne(ag Agent, from, to int) MigrationResult {
	m.t.Helper()
	res := m.plan(ag.DefinitionID, from, to, ag.ID)
	if len(res) != 1 || res[0].InstanceID != ag.ID {
		m.t.Fatalf("plan = %+v, want one result for %s", res, ag.ID)
	}
	return res[0]
}

func wantOutcome(t *testing.T, got MigrationResult, outcome string) {
	t.Helper()
	if got.Outcome != outcome {
		t.Fatalf("outcome = %s (%s), want %s; at %+v", got.Outcome, got.Reason, outcome, got.At)
	}
}

const migBase = `count("a");
const paid = signal("paid");
return paid;`

// The same code under another version number is the case a dry run exists to
// say yes to.
func TestMigrate_IdenticalCodeIsMigratable(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", migBase)
	m.run()
	ag := m.waiting("wf", StatusWaiting)
	m.define("wf", migBase+"\n// a comment only")
	before := m.counter.Load()
	got := m.planOne(ag, 1, 2)
	wantOutcome(t, got, MigrationMigratable)
	if got.Version != ag.Version {
		t.Errorf("plan fences version %d, the instance is at %d", got.Version, ag.Version)
	}
	if m.counter.Load() != before {
		t.Fatalf("the dry run ran the handler: %d -> %d", before, m.counter.Load())
	}
}

// Only what comes after the wait differs: the instance has not run it yet.
func TestMigrate_ChangeAfterTheWaitIsMigratable(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", migBase)
	m.run()
	ag := m.waiting("wf", StatusWaiting)
	m.define("wf", `count("a");
const paid = signal("paid");
count("after");
return { paid, extra: true };`)
	wantOutcome(t, m.planOne(ag, 1, 2), MigrationMigratable)
	if m.counter.Load() != 1 {
		t.Fatalf("handler ran %d times, want only the instance's own 1", m.counter.Load())
	}
}

// A call that was not there shifts every index after it: the calls recorded
// under those indexes would answer the wrong calls.
func TestMigrate_NewCallBeforeTheWaitIsDivergentAndNamed(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", migBase)
	m.run()
	ag := m.waiting("wf", StatusWaiting)
	m.define("wf", `count("a");
count("new");
const paid = signal("paid");
return paid;`)
	got := m.planOne(ag, 1, 2)
	wantOutcome(t, got, MigrationDivergent)
	if got.At == nil || got.At.Index != 1 || got.At.Now != "count" || !strings.Contains(got.At.Was, "signal") || got.At.Line != 2 || got.At.Col == 0 {
		t.Fatalf("divergence = %+v (%s), want call #1: was the signal wait, now count, on line 2", got.At, got.Reason)
	}
	if m.counter.Load() != 1 {
		t.Fatalf("the new call ran for real: handler count %d", m.counter.Load())
	}
}

func TestMigrate_ChangedArgumentsBeforeTheWaitAreDivergent(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", migBase)
	m.run()
	ag := m.waiting("wf", StatusWaiting)
	m.define("wf", strings.Replace(migBase, `count("a")`, `count("b")`, 1))
	got := m.planOne(ag, 1, 2)
	wantOutcome(t, got, MigrationDivergent)
	if got.At == nil || got.At.Index != 0 || got.At.Was != "count with other arguments" || got.At.Now != "count" || got.At.Line != 1 {
		t.Fatalf("divergence = %+v (%s)", got.At, got.Reason)
	}
	if m.counter.Load() != 1 {
		t.Fatalf("handler count %d: the changed call ran for real", m.counter.Load())
	}
}

// The wait itself is part of the instance's state: a signal under another
// name would never be delivered to it, and another timeout moves its deadline.
func TestMigrate_ChangedSignalNameOrTimeoutIsDivergent(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", `const p = signal("paid", {timeout: ms("1h")}); return p;`)
	m.run()
	ag := m.waiting("wf", StatusWaiting)

	m.define("wf", `const p = signal("paid", {timeout: ms("2h")}); return p;`)
	got := m.planOne(ag, 1, 2)
	wantOutcome(t, got, MigrationDivergent)
	if got.At == nil || got.At.Index != 0 || got.At.Was == got.At.Now || got.At.Line != 1 {
		t.Fatalf("timeout: divergence = %+v (%s)", got.At, got.Reason)
	}

	m.define("wf", `const p = signal("refunded", {timeout: ms("1h")}); return p;`)
	got = m.planOne(ag, 1, 3)
	wantOutcome(t, got, MigrationDivergent)
	if got.At == nil || !strings.Contains(got.At.Now, "refunded") || !strings.Contains(got.At.Was, "paid") {
		t.Fatalf("name: divergence = %+v (%s)", got.At, got.Reason)
	}

	m.define("wf", `const p = signal("paid", {timeout: ms("1h")}); return {p};`)
	wantOutcome(t, m.planOne(ag, 1, 4), MigrationMigratable)
}

// A sleeping instance is stopped at a sleep: the wake-up time is different on
// every run and must not make a faithful copy look different.
func TestMigrate_SleepingInstance(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", `count("a"); sleep(ms("1h")); return 1;`)
	m.run()
	ag := m.waiting("wf", StatusSleeping)

	m.define("wf", `count("a"); sleep(ms("1h")); return 2;`)
	wantOutcome(t, m.planOne(ag, 1, 2), MigrationMigratable)

	m.define("wf", `count("a"); sleep(ms("2h")); return 1;`)
	got := m.planOne(ag, 1, 3)
	wantOutcome(t, got, MigrationDivergent)
	if got.At == nil || got.At.Index != 1 || got.At.Line != 1 {
		t.Fatalf("divergence = %+v (%s)", got.At, got.Reason)
	}
}

// An instance waiting for a person is stopped at a call the policy holds, which
// never completed: its approval must be asked again, identically, by the new
// code.
func TestMigrate_ApprovalWaitingInstance(t *testing.T) {
	m := newMigRig(t)
	m.define("pay", approveFlow)
	m.run()
	ag := m.waitingOn("pay", `{"id":"inv-7"}`, StatusWaiting)

	m.define("pay", approveFlow+"\n// reworded below only")
	wantOutcome(t, m.planOne(ag, 1, 2), MigrationMigratable)

	m.define("pay", strings.Replace(approveFlow, "amount: 120", "amount: 130", 1))
	got := m.planOne(ag, 1, 3)
	wantOutcome(t, got, MigrationDivergent)
	if got.At == nil || !strings.Contains(got.At.Was, "approve:finance") || !strings.Contains(got.At.Was, "120") || !strings.Contains(got.At.Now, "130") {
		t.Fatalf("divergence = %+v (%s)", got.At, got.Reason)
	}

	m.define("pay", strings.Replace(approveFlow, `"finance"`, `"legal"`, 1))
	wantOutcome(t, m.planOne(ag, 1, 4), MigrationDivergent)
}

// Code that no longer reaches the wait, or fails on the way, cannot be
// proven to be the instance's.
func TestMigrate_CodeThatNeverWaitsOrThrowsIsDivergent(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", migBase)
	m.run()
	ag := m.waiting("wf", StatusWaiting)

	m.define("wf", `count("a"); return 1;`)
	got := m.planOne(ag, 1, 2)
	wantOutcome(t, got, MigrationDivergent)
	if got.At == nil || got.At.Index != 1 || !strings.Contains(got.Reason, "finishes") {
		t.Fatalf("divergence = %+v (%s)", got.At, got.Reason)
	}

	m.define("wf", `count("a"); throw new Error("nope"); signal("paid");`)
	got = m.planOne(ag, 1, 3)
	wantOutcome(t, got, MigrationDivergent)
	if !strings.Contains(got.Reason, "nope") {
		t.Fatalf("reason = %s", got.Reason)
	}
}

// A dry run is a read: the instance's log, its cache and its row are as they
// were, and it can be asked again with the same answer.
func TestMigrate_PlanWritesNothing(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", migBase)
	m.run()
	ag := m.waiting("wf", StatusWaiting)
	m.define("wf", migBase+"\n// v2")
	snapshot := func() [4]int {
		return [4]int{
			m.count(`SELECT count(*) FROM steps WHERE session_id = $1`, ag.ID),
			m.count(`SELECT count(*) FROM pack_calls WHERE session_id = $1`, ag.ID),
			int(m.agent(ag.ID).Version),
			m.count(`SELECT count(*) FROM events WHERE agent_id = $1`, ag.ID),
		}
	}
	before := snapshot()
	first := m.planOne(ag, 1, 2)
	second := m.planOne(ag, 1, 2)
	if first.Outcome != MigrationMigratable || second.Outcome != first.Outcome {
		t.Fatalf("plans: %+v %+v", first, second)
	}
	if after := snapshot(); after != before {
		t.Fatalf("a dry run changed the instance: %v -> %v", before, after)
	}
	if m.agent(ag.ID).Status != StatusWaiting || m.counter.Load() != 1 {
		t.Fatalf("status %s, handler runs %d", m.agent(ag.ID).Status, m.counter.Load())
	}
}

func TestMigrate_SkippedInstances(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", migBase)
	m.define("other", migBase)
	m.run()
	w := m.waiting("wf", StatusWaiting)
	o := m.waiting("other", StatusWaiting)
	done := m.startInstance("wf", `null`)
	m.waitStatus(done.ID, StatusWaiting, wait)
	m.mustSend(done.ID, "paid", `{}`)
	m.waitStatus(done.ID, StatusCompleted, wait)
	m.define("wf", migBase+"\n// v2")
	m.define("wf", migBase+"\n// v3")

	for name, c := range map[string]struct {
		ag   Agent
		from int
		want string
	}{
		"ended":              {done, 1, "ended"},
		"another definition": {o, 1, "instance of other"},
		"wrong version":      {w, 2, "runs version 1"},
	} {
		res := m.plan("wf", c.from, 3, c.ag.ID)
		got := res[0]
		if got.Outcome != MigrationSkipped || !strings.Contains(got.Reason, c.want) {
			t.Errorf("%s: %+v, want skipped (%s)", name, got, c.want)
		}
	}

	// Paused with an answer waiting to be taken: the log is about to change.
	if _, err := m.pool.Exec(context.Background(), `UPDATE agents SET status = 'paused', pending_resume = '{"kind":"delivered"}'::json WHERE id = $1`, w.ID); err != nil {
		t.Fatal(err)
	}
	if got := m.planOne(w, 1, 2); got.Outcome != MigrationSkipped || !strings.Contains(got.Reason, "answer") {
		t.Errorf("paused with a pending answer: %+v", got)
	}
	// Paused while it waits, with nothing to take, is as judgeable as waiting.
	if _, err := m.pool.Exec(context.Background(), `UPDATE agents SET pending_resume = NULL WHERE id = $1`, w.ID); err != nil {
		t.Fatal(err)
	}
	if got := m.planOne(w, 1, 2); got.Outcome != MigrationMigratable {
		t.Errorf("paused while waiting: %+v", got)
	}

	// A retired target takes no more instances.
	if _, err := m.pool.Exec(context.Background(), `UPDATE definitions SET retired_at = now() WHERE tenant_id = $1 AND id = 'wf' AND version = 2`, m.tenant.ID); err != nil {
		t.Fatal(err)
	}
	if got := m.planOne(w, 1, 2); got.Outcome != MigrationSkipped || !strings.Contains(got.Reason, "killed") {
		t.Errorf("retired target: %+v", got)
	}
}

// A running instance is between phases; its log is not at a wait.
func TestMigrate_RunningInstanceIsSkipped(t *testing.T) {
	m := newMigRig(t) // no worker: the instance stays at created
	m.define("wf", migBase)
	m.define("wf", migBase+"\n// v2")
	ag := m.startInstanceOf("wf", 1)
	got := m.planOne(ag, 1, 2)
	if got.Outcome != MigrationSkipped || !strings.Contains(got.Reason, "running") {
		t.Fatalf("%+v", got)
	}
}

// Without a list, every live instance of the version is considered, and the
// ones that are not at a wait say why not.
func TestMigrate_NoListTakesTheLiveInstancesOfTheVersion(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", migBase)
	m.run()
	a := m.waiting("wf", StatusWaiting)
	b := m.waiting("wf", StatusWaiting)
	done := m.startInstance("wf", `null`)
	m.waitStatus(done.ID, StatusWaiting, wait)
	m.mustSend(done.ID, "paid", `{}`)
	m.waitStatus(done.ID, StatusCompleted, wait)
	m.define("wf", migBase+"\n// v2")
	res := m.plan("wf", 1, 2)
	if len(res) != 2 {
		t.Fatalf("%d results %+v, want the two live instances", len(res), res)
	}
	got := map[string]string{}
	for _, r := range res {
		got[r.InstanceID] = r.Outcome
	}
	if got[a.ID] != MigrationMigratable || got[b.ID] != MigrationMigratable {
		t.Fatalf("results = %v", got)
	}
}

func TestMigrate_RefusesWhatCannotBePlanned(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", migBase)
	m.define("wf", migBase+"\n// v2")
	if _, err := m.eng.PutDefinition(context.Background(), m.tenant.ID, Definition{ID: "ag", Model: "m"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.eng.PutDefinition(context.Background(), m.tenant.ID, Definition{ID: "ag", Model: "m", SystemPrompt: "x"}); err != nil {
		t.Fatal(err)
	}
	for name, spec := range map[string]MigrationSpec{
		"same version":  {Definition: "wf", From: 1, To: 1},
		"no definition": {From: 1, To: 2},
		"zero version":  {Definition: "wf", From: 0, To: 2},
		"an agent":      {Definition: "ag", From: 1, To: 2},
		"too many":      {Definition: "wf", From: 1, To: 2, Instances: make([]string, maxMigrationInstances+1)},
	} {
		if _, err := m.eng.PlanMigration(context.Background(), m.tenant.ID, spec); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	if _, err := m.eng.PlanMigration(context.Background(), m.tenant.ID, MigrationSpec{Definition: "wf", From: 1, To: 9}); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown version: err = %v, want ErrNotFound", err)
	}
	// Another tenant's instance is no instance.
	other, _, err := m.eng.CreateTenant(context.Background(), "other")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.eng.PlanMigration(context.Background(), other.ID, MigrationSpec{Definition: "wf", From: 1, To: 2}); !errors.Is(err, ErrNotFound) {
		t.Errorf("another tenant's definition: err = %v, want ErrNotFound", err)
	}
}

// Pending PR8 (version()): a script that adds a call behind
// `when(..., version() >= 3)` must be migratable from version 2 to 3 for an
// instance that started at version 2, because the guarded call is not made
// for it. That test needs version() in the script and the simulator, and is
// added when PR8 lands.

// The divergence is one type shared with replay (scenario.Divergence); this
// pins the migration plan's JSON so moving it cannot change what a client of
// `workflow migrate` reads.
func TestMigrate_DivergenceJSONIsPinned(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", migBase)
	m.run()
	ag := m.waiting("wf", StatusWaiting)
	m.define("wf", `count("a");
count("new");
const paid = signal("paid");
return paid;`)
	got := m.planOne(ag, 1, 2)
	b, err := json.Marshal(got.At)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"index":1,"was":"wf.signal","now":"count","line":2,"col":6}`
	if string(b) != want {
		t.Fatalf("divergence JSON = %s\nwant %s", b, want)
	}
}
