package workflow

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// moveToNextVersion stores the same code as the next version of a definition and moves
// the instance onto it, which is all a later migration will do to the row:
// definition_version changes, run_version must not.
func (r *rig) moveToNextVersion(id, instance string) int {
	r.t.Helper()
	ctx := context.Background()
	var v int
	if err := r.pool.QueryRow(ctx,
		`INSERT INTO definitions (tenant_id, id, version, model, kind, code, agents, signals)
		 SELECT tenant_id, id, version + 1, model, kind, code, agents, signals FROM definitions
		  WHERE tenant_id = $1 AND id = $2 ORDER BY version DESC LIMIT 1 RETURNING version`,
		r.tenant.ID, id).Scan(&v); err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `UPDATE agents SET definition_version = $2 WHERE id = $1`, instance, v); err != nil {
		r.t.Fatal(err)
	}
	return v
}

// The run's number does not follow the instance to a new definition version:
// the script is replayed from the top after the sleep, and a branch written for
// "v2 and later" must take the same side the first half of the run saw.
func TestVersion_IsStableWhileTheInstanceMovesOn(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("pinned", `
const before = version();
sleep(1500);
const middle = version();
sleep(1500);
return { before, middle, after: version() };`)
	r.run()
	ag := r.startInstance("pinned", `null`)
	eventually(t, "the instance to sleep", wait, func() bool { return r.agent(ag.ID).Status == StatusSleeping })
	r.moveToNextVersion("pinned", ag.ID)
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if got.Output == nil || *got.Output != `{"before":1,"middle":1,"after":1}` {
		t.Fatalf("output = %v, want version() 1 on every side of both waits although the instance now holds version 2", deref(got.Output))
	}
}

// A new run is the one place the number is taken again.
func TestVersion_ContinueAsNewTakesTheThenPinnedVersion(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("rounds", `
if (when("first round", input.n === 1)) {
  sleep(1500);
  return continueAsNew({ n: 2, first: version() });
}
return { first: input.first, now: version() };`)
	r.run()
	ag := r.startInstance("rounds", `{"n": 1}`)
	eventually(t, "the first run to sleep", wait, func() bool { return r.agent(ag.ID).Status == StatusSleeping })
	r.moveToNextVersion("rounds", ag.ID)
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if got.Output == nil || *got.Output != `{"first":1,"now":2}` {
		t.Fatalf("output = %v, run_version %d, want the first run on 1 and the continuation on 2", deref(got.Output), got.RunVersion)
	}
	if got.RunVersion != 2 {
		t.Fatalf("run_version = %d, want 2", got.RunVersion)
	}
}

// An instance of the second published version starts on it.
func TestVersion_AFreshInstanceStartsOnTheLatest(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("fresh", `return version();`)
	r.defineWorkflow("fresh", `return version();`)
	r.run()
	ag := r.startInstance("fresh", `null`)
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if got.Output == nil || *got.Output != `2` || got.RunVersion != 2 {
		t.Fatalf("output = %v, run_version %d, want 2", got.Output, got.RunVersion)
	}
}

// The simulator answers what a run of the definition would: its own version,
// or the one a dry run asks for.
func TestVersion_SimulatorParity(t *testing.T) {
	r := newSimRig(t)
	sc := &scenario.Scenario{Name: "v", Definition: json.RawMessage(`{"id":"wf","kind":"workflow"}`), Input: json.RawMessage(`null`)}
	def := Definition{ID: "wf", Kind: KindWorkflow, Version: 4, Code: `return { v: version(), new: when("new from v3", version() >= 3) };`}
	res := r.one(sc, def, "")
	if res.Status != scenario.StatusCompleted || string(res.Output) != `{"v":4,"new":true}` {
		t.Fatalf("status %s output %s failure %q", res.Status, res.Output, res.Failure)
	}
	rec := simulateRunWith(context.Background(), withSimDefaults(r.opts), SimulationInput{Scenario: sc, Definition: def}, 1, simHooks{runVersion: 2})
	if string(rec.Output) != `{"v":2,"new":false}` {
		t.Fatalf("with a run pinned at 2: %s", rec.Output)
	}
}

// version() takes no call index: a script without it keeps its keys, and one
// with it keeps the keys of the calls after it.
func TestVersion_TakesNoCallIndex(t *testing.T) {
	r := newSimRig(t)
	sc := &scenario.Scenario{Name: "v", Definition: json.RawMessage(`{"id":"wf","kind":"workflow"}`), Input: json.RawMessage(`null`)}
	plain := r.one(sc, Definition{ID: "wf", Kind: KindWorkflow, Version: 1, Code: `stage("a"); sleep(5); return 1;`}, "")
	with := r.one(sc, Definition{ID: "wf", Kind: KindWorkflow, Version: 1, Code: `stage("a"); const v = version(); sleep(5); return v;`}, "")
	a, b := callNames(plain), callNames(with)
	if a != b || a == "" {
		t.Fatalf("calls differ: %q vs %q", a, b)
	}
}

func callNames(res scenario.Result) string {
	var n []string
	for _, c := range res.Calls {
		n = append(n, c.Name)
	}
	return strings.Join(n, ",")
}

func deref(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}
