package workflow

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

// These are the false positives and false negatives an adversarial review of
// the first dry run found. Where a wrong "migratable" would hurt, the test
// applies the migration by hand (what the apply of a later PR does: rewrite
// the stored script and the version) to show the harm the plan must foresee.

const declinedFlow = `const ok = approve("finance", {amount: 1});
const p = signal("paid");
return {ok, p};`

func (m *migRig) waitSignalWait(id string) Agent {
	m.t.Helper()
	eventually(m.t, "the signal wait", wait, func() bool {
		a := m.agent(id)
		return a.Suspension != nil && a.Suspension.Call.Name == "wf.signal"
	})
	return m.agent(id)
}

// A declined approval has no cache record, and the replay is declined again
// from the log. Identical code must be migratable, and after the apply the
// instance must not ask again.
func TestMigrate_DeclinedApprovalBeforeTheWaitIsMigratable(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", declinedFlow)
	m.run()
	ag := m.startInstance("wf", `null`)
	ap := m.waitApproval("pending")
	if err := m.decide(ap.ID, false, Actor{Name: "f", Roles: []string{"finance"}}); err != nil {
		t.Fatal(err)
	}
	ag = m.waitSignalWait(ag.ID)
	m.define("wf", declinedFlow+"\n// v2")
	wantOutcome(t, m.planOne(ag, 1, 2), MigrationMigratable)

	manualApply(t, m.rig, ag, declinedFlow+"\n// v2", 2)
	m.mustSend(ag.ID, "paid", `{}`)
	done := m.waitStatus(ag.ID, StatusCompleted, wait)
	if n := m.count(`SELECT count(*) FROM approvals WHERE agent_id = $1`, ag.ID); n != 1 {
		t.Fatalf("%d approvals after the apply, want the one that was declined", n)
	}
	if !strings.Contains(*done.Output, `"ok":false`) {
		t.Fatalf("output = %s, want the decline kept", *done.Output)
	}
}

func TestMigrate_GrantedApprovalBeforeTheWaitIsMigratable(t *testing.T) {
	m := newMigRig(t)
	m.define("wf", declinedFlow)
	m.run()
	ag := m.startInstance("wf", `null`)
	ap := m.waitApproval("pending")
	if err := m.decide(ap.ID, true, Actor{Name: "f", Roles: []string{"finance"}}); err != nil {
		t.Fatal(err)
	}
	ag = m.waitSignalWait(ag.ID)
	m.define("wf", declinedFlow+"\n// v2")
	wantOutcome(t, m.planOne(ag, 1, 2), MigrationMigratable)
}

// A call its Validate refused and the script caught has no record either; it
// is refused again, the same way.
func TestMigrate_CaughtValidateRefusalIsMigratableUnlessItChanges(t *testing.T) {
	newV := func(reject string) agentloop.Capability {
		return agentloop.Capability{
			Name: "v", Description: "v",
			Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
				return []sandbox.Pack{{
					Name: "v", Description: "v", Prompt: "declare function v(a: string): string;",
					Funcs: []sandbox.FuncSpec{{
						Name: "v", Class: sandbox.Write,
						Validate: func(c sandbox.Call) error {
							if c.String(0) == reject {
								return errors.New("v: refused")
							}
							return nil
						},
						Handler:  func(sandbox.Call) (any, error) { return "ok", nil },
						Simulate: func(sandbox.Call, *sandbox.SimState) (any, error) { return "ok", nil },
					}},
				}}, nil
			},
		}
	}
	reject := atomic.Value{}
	reject.Store("bad")
	cp := agentloop.Capability{Name: "v", Description: "v", Build: func(b agentloop.BuildContext) ([]sandbox.Pack, error) {
		return newV(reject.Load().(string)).Build(b)
	}}
	r := newRig(t, func(o *Options) { o.Capabilities = map[string]agentloop.Capability{"v": cp} })
	m := &migRig{rig: r}
	code := `let e = null; try { v("bad"); } catch (x) { e = String(x); }
const p = signal("paid");
return {e, p};`
	put := func(c string) { m.defineWF("wf", c, func(d *Definition) { d.Packs = []string{"v"} }) }
	put(code)
	m.run()
	ag := m.waiting("wf", StatusWaiting)
	put(code + "\n// v2")
	wantOutcome(t, m.planOne(ag, 1, 2), MigrationMigratable)

	// The pack stops refusing "bad": the script would now be answered where
	// the instance was refused.
	reject.Store("other")
	got := m.planOne(ag, 1, 2)
	wantOutcome(t, got, MigrationDivergent)
	if got.At == nil || got.At.Index != 0 {
		t.Fatalf("divergence = %+v", got.At)
	}
}

// A wait that was answered before the one the instance is at now is part of
// the log, and the replay passes it.
func TestMigrate_EarlierAnsweredSignalIsMigratable(t *testing.T) {
	m := newMigRig(t)
	code := `const a = signal("a"); count("x"); const b = signal("b"); return {a, b};`
	m.define("wf", code)
	m.run()
	ag := m.waiting("wf", StatusWaiting)
	m.mustSend(ag.ID, "a", `{"v":1}`)
	eventually(t, "second wait", wait, func() bool {
		a := m.agent(ag.ID)
		return a.Suspension != nil && a.Suspension.Call.Index == 2
	})
	ag = m.agent(ag.ID)
	m.define("wf", code+"\n// v2")
	wantOutcome(t, m.planOne(ag, 1, 2), MigrationMigratable)
	m.define("wf", `const a = signal("a"); count("x"); const b = signal("b"); return {a, b, v: a.payload.v};`)
	wantOutcome(t, m.planOne(ag, 1, 3), MigrationMigratable)
}

// The first false positive: a record that matches but that the new definition
// would not deliver (a lower result cap, caught by the script) sends the
// script down another path after the apply, and the side effect runs again.
func TestMigrate_AResultTheNewCapWouldRefuseIsDivergent(t *testing.T) {
	m := newMigRig(t)
	big := strings.Repeat("z", 4000)
	code := `let r; try { r = count("` + big + `"); } catch (e) { r = "failed"; }
const p = signal("paid");
if (when("failed", r === "failed")) count("again");
return {p, r};`
	m.define("wf", code)
	m.run()
	ag := m.waiting("wf", StatusWaiting)
	m.defineWF("wf", code, func(d *Definition) { d.Packs = []string{"count"}; d.Limits.MaxResultBytes = 1024 })
	got := m.planOne(ag, 1, 2)
	wantOutcome(t, got, MigrationDivergent)
	if got.At == nil || got.At.Index != 0 || !strings.Contains(got.At.Now, "KB") {
		t.Fatalf("divergence = %+v (%s)", got.At, got.Reason)
	}

	before := m.counter.Load()
	manualApply(t, m.rig, m.agent(ag.ID), code, 2)
	m.mustSend(ag.ID, "paid", `{}`)
	m.waitStatus(ag.ID, StatusCompleted, wait)
	if m.counter.Load() == before {
		t.Fatal("the apply no longer repeats the side effect: this test proves nothing")
	}
}

// A definition that no longer enables the pack a recorded call came from
// cannot make that call, so the script is stopped where the instance was not.
func TestMigrate_ADroppedPackIsDivergent(t *testing.T) {
	m := newMigRig(t)
	code := `count("a");
const p = signal("paid");
return p;`
	m.define("wf", code)
	m.run()
	ag := m.waiting("wf", StatusWaiting)
	m.defineWF("wf", code+"\n// v2", func(d *Definition) { d.Packs = nil })
	got := m.planOne(ag, 1, 2)
	wantOutcome(t, got, MigrationDivergent)
	if m.counter.Load() != 1 {
		t.Fatalf("handler ran %d times", m.counter.Load())
	}
}

// A call that stores no arguments cannot vouch for itself: 100 and 5000 look
// the same in the record.
func TestMigrate_AMarkedCallBeforeTheWaitCannotBeProven(t *testing.T) {
	var n atomic.Int64
	var last atomic.Value
	cp := agentloop.Capability{
		Name: "pay", Description: "pay",
		Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{{
				Name: "pay", Description: "pay", Prompt: "declare function pay(amount: number): null;",
				Funcs: []sandbox.FuncSpec{{
					Name: "pay", Class: sandbox.Write, Sensitive: true,
					Handler:  func(c sandbox.Call) (any, error) { n.Add(1); last.Store(c.Arg(0)); return nil, nil },
					Simulate: func(sandbox.Call, *sandbox.SimState) (any, error) { return nil, nil },
				}},
			}}, nil
		},
	}
	r := newRig(t, func(o *Options) { o.Capabilities = map[string]agentloop.Capability{"pay": cp} })
	put := func(c string) { r.defineWF("wf", c, func(d *Definition) { d.Packs = []string{"pay"} }) }
	put(`const amount = 100; pay(amount); const p = signal("paid"); return {charged: amount};`)
	r.run()
	ag := r.waitStatus(r.startInstance("wf", `null`).ID, StatusWaiting, wait)
	newCode := `const amount = 5000; pay(amount); const p = signal("paid"); return {charged: amount};`
	put(newCode)
	res, err := r.eng.PlanMigration(t.Context(), r.tenant.ID, MigrationSpec{Definition: "wf", From: 1, To: 2, Instances: []string{ag.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if res[0].Outcome != MigrationDivergent || !strings.Contains(res[0].Reason, "cannot be proven: pay is marked and stores no arguments") ||
		res[0].At == nil || res[0].At.Index != 0 {
		t.Fatalf("plan = %+v at %+v", res[0], res[0].At)
	}
	// Even identical code is refused: the record cannot tell.
	put(`const amount = 100; pay(amount); const p = signal("paid"); return {charged: amount};`)
	res, _ = r.eng.PlanMigration(t.Context(), r.tenant.ID, MigrationSpec{Definition: "wf", From: 1, To: 3, Instances: []string{ag.ID}})
	if res[0].Outcome != MigrationDivergent {
		t.Fatalf("identical code with a marked call: %+v", res[0])
	}
	// What the apply of the 5000 version would have claimed: charged 5000
	// while the handler ran with 100.
	manualApply(t, r, r.agent(ag.ID), newCode, 2)
	r.mustSend(ag.ID, "paid", `{}`)
	done := r.waitStatus(ag.ID, StatusCompleted, wait)
	if n.Load() != 1 || fmt.Sprint(last.Load()) != "100" || *done.Output != `{"charged":5000}` {
		t.Fatalf("pay ran %d times with %v, output %s: the harm this test documents is gone", n.Load(), last.Load(), *done.Output)
	}
}

// What Validate reads must be what production reads: an agent version that
// was killed after the new definition pinned it is refused at the spawn.
func TestMigrate_APinnedAgentThatWasKilledIsDivergent(t *testing.T) {
	r := newChildRig(t, map[string][]string{"m-a1": {fakellm.Script(`answer("done")`), fakellm.Script(`answer("done")`)}}, nil)
	r.defineAgent("a1", "m-a1")
	if _, err := r.eng.PutDefinition(t.Context(), r.tenant.ID, Definition{ID: "a1", Model: "m-a1", SystemPrompt: "v2"}); err != nil {
		t.Fatal(err)
	}
	code := `const x = agent("a1", "hi"); const p = signal("paid"); return {x, p};`
	put := func(pin int, c string) {
		if _, err := r.eng.PutDefinition(t.Context(), r.tenant.ID, Definition{ID: "wf", Kind: KindWorkflow, Code: c, Agents: map[string]int{"a1": pin}}); err != nil {
			t.Fatal(err)
		}
	}
	put(1, code)
	r.run()
	ag := r.startInstance("wf", `null`)
	eventually(t, "signal wait", wait, func() bool {
		a := r.agent(ag.ID)
		return a.Suspension != nil && a.Suspension.Call.Name == "wf.signal"
	})
	newCode := code + "\n// v2 pins a1@2"
	put(2, newCode)
	plan := func() MigrationResult {
		res, err := r.eng.PlanMigration(t.Context(), r.tenant.ID, MigrationSpec{Definition: "wf", From: 1, To: 2, Instances: []string{ag.ID}})
		if err != nil {
			t.Fatal(err)
		}
		return res[0]
	}
	if got := plan(); got.Outcome != MigrationMigratable {
		t.Fatalf("a1@2 is open: %+v", got)
	}
	if _, err := r.pool.Exec(t.Context(), `UPDATE definitions SET retired_at = now() WHERE tenant_id = $1 AND id = 'a1' AND version = 2`, r.tenant.ID); err != nil {
		t.Fatal(err)
	}
	got := plan()
	if got.Outcome != MigrationDivergent || got.At == nil || got.At.Index != 0 || !strings.Contains(got.At.Now, "killed") {
		t.Fatalf("plan = %+v at %+v", got, got.At)
	}
	manualApply(t, r, r.agent(ag.ID), newCode, 2)
	r.mustSend(ag.ID, "paid", `{}`)
	eventually(t, "end", wait, func() bool { s := r.agent(ag.ID).Status; return s == StatusCompleted || s == StatusFailed })
	if r.agent(ag.ID).Status != StatusFailed {
		t.Fatal("the instance no longer fails after the apply: this test proves nothing")
	}
}

// Another spawn is a changed call, and the changed pin is named as such.
func TestMigrate_SpawningAnotherAgentIsDivergent(t *testing.T) {
	r := newChildRig(t, map[string][]string{}, nil)
	r.defineAgent("a1", "m-a1")
	r.defineAgent("a2", "m-a2")
	code := `const x = agent("a1", "hi"); return x;`
	r.defineParent("wf", code, []string{"a1", "a2"})
	r.run()
	ag := r.startInstance("wf", `null`)
	eventually(t, "wait on child", wait, func() bool { return r.agent(ag.ID).Suspension != nil })
	ag = r.agent(ag.ID)
	plan := func(to int) MigrationResult {
		res, err := r.eng.PlanMigration(t.Context(), r.tenant.ID, MigrationSpec{Definition: "wf", From: 1, To: to, Instances: []string{ag.ID}})
		if err != nil {
			t.Fatal(err)
		}
		return res[0]
	}
	r.defineParent("wf", code+"\n//v2", []string{"a1", "a2"})
	if got := plan(2); got.Outcome != MigrationMigratable {
		t.Fatalf("identical: %+v", got)
	}
	r.defineParent("wf", `const x = agent("a2", "hi"); return x;`, []string{"a1", "a2"})
	if got := plan(3); got.Outcome != MigrationDivergent || got.At == nil || got.At.Index != 0 {
		t.Fatalf("other agent: %+v", got)
	}
}

// Calls with effects stage nothing and write nothing in a plan, and each kind
// of change names its own call.
func TestMigrate_EffectsAndCorrelateChangesNameTheirCall(t *testing.T) {
	rec := &recorder{}
	r, _ := effectRig(t, rec, nil)
	put := func(c string) {
		if _, err := r.eng.PutDefinition(t.Context(), r.tenant.ID, Definition{ID: "wf", Kind: KindWorkflow, Code: c, Packs: []string{"notify"}, AllowIrreversible: []string{"notify"}}); err != nil {
			t.Fatal(err)
		}
	}
	base := `stage("one");
correlate("k-1");
notify("bob@x");
stage("two");
const p = signal("paid");
return p;`
	put(base)
	r.run()
	ag := r.waitStatus(r.startInstance("wf", `null`).ID, StatusWaiting, wait)
	snap := func() [6]int {
		return [6]int{
			r.count(`SELECT count(*) FROM outbox`), r.count(`SELECT count(*) FROM approvals`), r.count(`SELECT count(*) FROM events`),
			r.count(`SELECT count(*) FROM steps`), r.count(`SELECT count(*) FROM pack_calls`), r.count(`SELECT count(*) FROM agents`),
		}
	}
	// The effect is delivered by a worker after the instance waits; its
	// delivered event is part of the picture a plan must leave alone, so it
	// is waited for and not raced.
	eventually(t, "the effect to be delivered", wait, func() bool { return r.eventCount(ag.ID, "effect_delivered") == 1 })
	before := snap()
	cases := []struct {
		code      string
		migrate   bool
		idx, line int
	}{
		{base + "\n//same", true, 0, 0},
		{strings.Replace(base, `stage("two");`, `stage("deux");`, 1), false, 3, 4},
		{strings.Replace(base, `correlate("k-1")`, `correlate("k-2")`, 1), false, 1, 2},
		{strings.Replace(base, `notify("bob@x")`, `notify("eve@x")`, 1), false, 2, 3},
		{strings.Replace(base, "notify(\"bob@x\");\n", "", 1), false, 2, 3},
	}
	for i, c := range cases {
		put(c.code)
		res, err := r.eng.PlanMigration(t.Context(), r.tenant.ID, MigrationSpec{Definition: "wf", From: 1, To: i + 2, Instances: []string{ag.ID}})
		if err != nil {
			t.Fatal(err)
		}
		got := res[0]
		if c.migrate != (got.Outcome == MigrationMigratable) {
			t.Fatalf("case %d: %+v", i, got)
		}
		if !c.migrate && (got.At == nil || got.At.Index != c.idx || got.At.Line != c.line) {
			t.Fatalf("case %d: divergence %+v, want call #%d on line %d (%s)", i, got.At, c.idx, c.line, got.Reason)
		}
	}
	if rec.count() != 1 || snap() != before {
		t.Fatalf("deliveries %d, rows %v -> %v: a plan must change nothing", rec.count(), before, snap())
	}
}

// version() answers what the instance's run started with, so a call behind
// version() >= N is not made by an instance of an older run, and adding it
// keeps the instance migratable; the same call unguarded is not.
func TestMigrate_VersionGuardedCallIsMigratable(t *testing.T) {
	m := newMigRig(t)
	base := `count("a");
const p = signal("paid");
return p;`
	m.define("wf", base)
	m.run()
	ag := m.waiting("wf", StatusWaiting)

	m.define("wf", `count("a");
if (when("new behaviour", version() >= 2)) { count("extra"); }
const p = signal("paid");
return p;`)
	wantOutcome(t, m.planOne(ag, 1, 2), MigrationMigratable)

	m.define("wf", `count("a");
if (when("this run", version() >= 1)) { count("extra"); }
const p = signal("paid");
return p;`)
	got := m.planOne(ag, 1, 3)
	wantOutcome(t, got, MigrationDivergent)
	if got.At == nil || got.At.Index != 1 || got.At.Now != "count" {
		t.Fatalf("divergence = %+v", got.At)
	}
	if m.counter.Load() != 1 {
		t.Fatalf("handler ran %d times", m.counter.Load())
	}
}

// manualApply does what PR10 is planned to do, minus events: rewrite the
// stored script and definition_version.
func manualApply(t *testing.T, r *rig, ag Agent, newCode string, to int) {
	t.Helper()
	ctx := t.Context()
	script := wrapWorkflow(newCode)
	var seq int64
	if err := r.pool.QueryRow(ctx, `SELECT seq FROM steps WHERE session_id=$1 AND run_id=$2 AND step_type='execute_js' ORDER BY seq DESC LIMIT 1`, ag.ID, ag.RunID).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `UPDATE steps SET content=$3 WHERE session_id=$1 AND seq=$2`, ag.ID, seq, script); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `UPDATE steps SET tool_args = jsonb_set(tool_args::jsonb, '{script}', to_jsonb($3::text))::json WHERE session_id=$1 AND run_id=$2 AND step_type='user'`, ag.ID, ag.RunID, script); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `UPDATE agents SET definition_version=$2, version=version+1 WHERE id=$1`, ag.ID, to); err != nil {
		t.Fatal(err)
	}
}

// A Validate that reads the host through c.Simulated() (a file's existence, a
// command on the PATH) gets an empty simulated world in a simulated gate and
// would refuse what production accepts. The dry run is not a simulation, so
// it reads as production does; its handlers are cut off by the observer.
func TestMigrate_ValidateSeesTheHostNotASimulation(t *testing.T) {
	var handler atomic.Int64
	cp := agentloop.Capability{
		Name: "host", Description: "host",
		Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{{
				Name: "host", Description: "host", Prompt: "declare function host(a: string): string;",
				Funcs: []sandbox.FuncSpec{{
					Name: "host", Class: sandbox.Read,
					Validate: func(c sandbox.Call) error {
						if c.Simulated() != nil {
							return errors.New("host: the world is simulated")
						}
						return nil
					},
					Handler:      func(sandbox.Call) (any, error) { handler.Add(1); return "ok", nil },
					NoSimulation: "reads the host",
				}},
			}}, nil
		},
	}
	r := newRig(t, func(o *Options) { o.Capabilities = map[string]agentloop.Capability{"host": cp} })
	m := &migRig{rig: r}
	code := `host("a"); const p = signal("paid"); host("b"); return p;`
	put := func(c string) { m.defineWF("wf", c, func(d *Definition) { d.Packs = []string{"host"} }) }
	put(code)
	m.run()
	ag := m.waiting("wf", StatusWaiting)
	put(code + "\n// v2")
	wantOutcome(t, m.planOne(ag, 1, 2), MigrationMigratable)
	put(`host("a"); host("new"); const p = signal("paid"); return p;`)
	wantOutcome(t, m.planOne(ag, 1, 3), MigrationDivergent)
	if handler.Load() != 1 {
		t.Fatalf("the pack's handler ran %d times, want the instance's one", handler.Load())
	}
}
