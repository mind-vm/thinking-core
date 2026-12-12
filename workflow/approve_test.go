package workflow

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// approveFlow asks finance and branches on the answer. The branch is what a
// denial must be able to reach: a throw would end the instance instead.
const approveFlow = `
stage("ask");
const ok = approve("finance", { invoice: input.id, amount: 120 });
if (when("finance said yes", ok)) {
  return { ok: true, path: "paid" };
}
stage("refused");
return { ok: false, path: "refused" };`

func (r *rig) setApprovers(rules string) {
	r.t.Helper()
	if _, err := r.pool.Exec(context.Background(), `UPDATE tenants SET policy = $2::json WHERE id = $1`, r.tenant.ID, rules); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) decide(id string, approve bool, who Actor) error {
	return r.eng.Decide(context.Background(), r.tenant.ID, id, Decision{Approve: approve, Reason: "because", Actor: who})
}

func TestApprove_GrantedReturnsTrueAndOnlyTheRoleMayDecide(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("pay", approveFlow)
	r.run()
	ag := r.startInstance("pay", `{"id":"inv-7"}`)
	ap := r.waitApproval("pending")

	if ap.Func != "approve:finance" || ap.Role != "finance" || ap.Class != "write" {
		t.Fatalf("approval = func %q role %q class %q", ap.Func, ap.Role, ap.Class)
	}
	if !strings.Contains(string(ap.Payload), "inv-7") || !strings.Contains(ap.Question, "finance") {
		t.Fatalf("the approver is not shown the data: question %q payload %s", ap.Question, ap.Payload)
	}
	evs := r.eventTypes(ag.ID, "approval")
	if len(evs) != 1 || evs[0]["func"] != "approve:finance" || evs[0]["role"] != "finance" {
		t.Fatalf("approval events = %v", evs)
	}

	// The default role of the tenant's rules is not the role asked.
	for _, who := range []Actor{{Name: "nora"}, {Name: "al", Roles: []string{"approver"}}, {Name: "lena", Roles: []string{"legal"}}} {
		if err := r.decide(ap.ID, true, who); !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s decided a question for finance: %v", who.Name, err)
		}
	}
	if got := r.onlyApproval("pending"); got.ID != ap.ID {
		t.Fatal("a refused decision changed the approval")
	}
	if err := r.decide(ap.ID, true, Actor{Name: "fiona", Roles: []string{"finance"}}); err != nil {
		t.Fatal(err)
	}
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if got.Output == nil || *got.Output != `{"ok":true,"path":"paid"}` {
		t.Fatalf("output = %v, want ok:true", got.Output)
	}
	if names := stageNames(r.eventTypes(ag.ID, "stage")); names != "ask" {
		t.Fatalf("stages = %s", names)
	}
	if evs := r.eventTypes(ag.ID, "approval_decided"); len(evs) != 1 || evs[0]["by"] != "fiona" || evs[0]["status"] != "approved" {
		t.Fatalf("approval_decided = %v", evs)
	}
}

// The tenant's approver rules are about gated calls. approve() names its
// approver in the script, so a rule must neither lock that role out nor hand
// the question to someone else.
func TestApprove_IgnoresTheTenantsApproverRules(t *testing.T) {
	r := newRig(t, nil)
	r.setApprovers(`{"approvers":[{"roles":["boss"]}]}`) // a catch-all rule
	r.defineWorkflow("pay", approveFlow)
	r.run()
	ag := r.startInstance("pay", `{"id":"a"}`)
	ap := r.waitApproval("pending")

	if err := r.decide(ap.ID, true, Actor{Name: "bo", Roles: []string{"boss"}}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("the catch-all rule's role decided a question for finance: %v", err)
	}
	if err := r.decide(ap.ID, true, Actor{Name: "fiona", Roles: []string{"finance"}}); err != nil {
		t.Fatalf("finance is locked out by a rule that is not about approve(): %v", err)
	}
	r.waitStatus(ag.ID, StatusCompleted, wait)
}

func TestApprove_AdminMayAlwaysDecide(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("pay", approveFlow)
	r.run()
	ag := r.startInstance("pay", `{"id":"a"}`)
	ap := r.waitApproval("pending")
	if err := r.decide(ap.ID, true, Actor{Name: "tenant", Admin: true}); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(ag.ID, StatusCompleted, wait)
}

func TestApprove_DeniedReturnsFalseAndTheWorkflowBranches(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("pay", approveFlow)
	r.run()
	ag := r.startInstance("pay", `{"id":"a"}`)
	ap := r.waitApproval("pending")
	if err := r.decide(ap.ID, false, Actor{Name: "fiona", Roles: []string{"finance"}}); err != nil {
		t.Fatal(err)
	}
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if got.Output == nil || *got.Output != `{"ok":false,"path":"refused"}` {
		t.Fatalf("output = %v: a denial is an answer, not an error", got.Output)
	}
	if names := stageNames(r.eventTypes(ag.ID, "stage")); names != "ask,refused" {
		t.Fatalf("stages = %s", names)
	}
	if got := r.onlyApproval("denied"); got.DecisionReason != "because" {
		t.Fatalf("denied approval = %+v", got)
	}
}

func TestApprove_TTLExpiryReturnsFalse(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("pay", `
const ok = approve("finance", { a: 1 }, { ttl: 1000 });
return { ok: ok };`)
	r.run()
	ag := r.startInstance("pay", `null`)
	got := r.waitApproval("expired")
	if got.DecidedBy != "system" || got.DecisionReason != expiredReason {
		t.Fatalf("expired approval = %+v", got)
	}
	if d := got.ExpiresAt.Sub(got.CreatedAt); d < 900*time.Millisecond || d > 5*time.Second {
		t.Fatalf("expires %v after it was asked, want about the ttl of 1s and not the default %v", d, 72*time.Hour)
	}
	out := r.waitStatus(ag.ID, StatusCompleted, wait)
	if out.Output == nil || *out.Output != `{"ok":false}` {
		t.Fatalf("output = %v: an expiry is a no, not an error", out.Output)
	}
}

// The ttl may be given as a duration, which is how a script reads it.
func TestApprove_TTLTakesADuration(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("pay", `approve("finance", null, { ttl: ms("2h") }); return null;`)
	r.run()
	r.startInstance("pay", `null`)
	ap := r.waitApproval("pending")
	if d := ap.ExpiresAt.Sub(ap.CreatedAt); d < 119*time.Minute || d > 121*time.Minute {
		t.Fatalf("expires after %v, want 2h", d)
	}
}

// The script runs again from the top after every wait. The question is asked
// once, and the yes is not asked for again by the re-run after the sleep.
func TestApprove_RerunDoesNotAskAgain(t *testing.T) {
	cp, counter := fakellm.CountingPack("count", sandbox.Write)
	r := newRig(t, func(o *Options) { o.Capabilities = map[string]agentloop.Capability{"count": cp} })
	r.defineWorkflow("pay", `
count("before");
const ok = approve("finance", { a: 1 });
count("after");
sleep(1200);
stage("done");
return { ok: ok };`, "count")
	r.run()
	ag := r.startInstance("pay", `null`)
	ap := r.waitApproval("pending")
	if err := r.decide(ap.ID, true, Actor{Name: "fiona", Roles: []string{"finance"}}); err != nil {
		t.Fatal(err)
	}
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if got.Output == nil || *got.Output != `{"ok":true}` {
		t.Fatalf("output = %v", got.Output)
	}
	if n := r.count(`SELECT count(*) FROM approvals WHERE agent_id = $1`, ag.ID); n != 1 {
		t.Fatalf("approvals = %d, want 1: the re-run after the sleep asked again", n)
	}
	if evs := r.eventTypes(ag.ID, "approval"); len(evs) != 1 {
		t.Fatalf("approval events = %d, want 1", len(evs))
	}
	// Two scripts' worth of runs went through approve(); each count call ran
	// once, so the re-runs were served from the cache.
	if counter.Load() != 2 {
		t.Fatalf("count ran %d times, want 2 (before and after, once each)", counter.Load())
	}
}

// Two approve() calls are two questions, even with the same role and data: a
// yes is for the call it answered.
func TestApprove_EachCallIsItsOwnQuestion(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("pay", `
const a = approve("finance", { x: 1 });
const b = approve("finance", { x: 1 });
return [a, b];`)
	r.run()
	ag := r.startInstance("pay", `null`)
	first := r.waitApproval("pending")
	if err := r.decide(first.ID, true, Actor{Admin: true, Name: "t"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a second question", wait, func() bool {
		return r.count(`SELECT count(*) FROM approvals WHERE agent_id = $1 AND status = 'pending'`, ag.ID) == 1
	})
	var second Approval
	as, _ := r.eng.Approvals(context.Background(), r.tenant.ID, "pending")
	second = as[0]
	if second.ID == first.ID {
		t.Fatal("the second approve() was answered by the first yes")
	}
	if err := r.decide(second.ID, false, Actor{Admin: true, Name: "t"}); err != nil {
		t.Fatal(err)
	}
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if got.Output == nil || *got.Output != `[true,false]` {
		t.Fatalf("output = %v", got.Output)
	}
}

// A mistake in the call is an error the author sees, not a quiet no.
func TestApprove_BadArgumentsFailTheInstance(t *testing.T) {
	for _, tc := range []struct{ name, code, want string }{
		{"empty role", `return approve("", {});`, "role"},
		{"role that is not a name", `return approve("fin ance", {});`, "role"},
		{"ttl not a number", `return approve("finance", {}, { ttl: "soon" });`, "ms:"},
		{"ttl zero", `return approve("finance", {}, { ttl: 0 });`, "ttl"},
		{"ttl too long", `return approve("finance", {}, { ttl: ms("400d") });`, "ttl"},
		{"options not an object", `return approve("finance", {}, 5);`, "options object"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, nil)
			r.defineWorkflow("w", tc.code)
			r.run()
			ag := r.startInstance("w", `null`)
			eventually(t, "the instance to fail", wait, func() bool { return r.agent(ag.ID).Status == StatusFailed })
			if f := r.agent(ag.ID).Failure; !strings.Contains(f, tc.want) {
				t.Fatalf("failure = %q, want it to mention %q", f, tc.want)
			}
			if n := r.count(`SELECT count(*) FROM approvals`); n != 0 {
				t.Fatalf("%d approvals were opened for a call that could not run", n)
			}
		})
	}
}

// The script's own catch sees an error from approve() only for a mistake,
// never for a no: a no is a return value.
func TestApprove_ANoIsNotCaught(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("w", `
let how = "none";
try {
  const ok = approve("finance", {});
  if (when("said yes", ok)) { how = "yes"; } else { how = "no"; }
} catch (e) { how = "threw"; }
return how;`)
	r.run()
	ag := r.startInstance("w", `null`)
	ap := r.waitApproval("pending")
	if err := r.decide(ap.ID, false, Actor{Admin: true, Name: "t"}); err != nil {
		t.Fatal(err)
	}
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if got.Output == nil || *got.Output != `"no"` {
		t.Fatalf("output = %v", got.Output)
	}
}

// Simulation of workflows is not built yet. A workflow that asks a person must
// be refused whole, not run with a default yes and not left waiting for an
// answer nobody can give.
func TestApprove_SimulationFailsClosed(t *testing.T) {
	sc, err := scenario.Parse([]byte("name: s\nagent: w\ninput: go\nllm:\n  - script: |\n      answer(\"x\")\n"))
	if err != nil {
		t.Fatal(err)
	}
	def := Definition{ID: "w", Kind: KindWorkflow, Code: `return approve("finance", {});`}
	_, err = Simulate(context.Background(), Options{}, SimulationInput{Scenario: sc, Definition: def})
	if err == nil || !strings.Contains(err.Error(), "workflow") {
		t.Fatalf("Simulate of a workflow = %v, want a refusal", err)
	}
}

// approve() is a question to a person whatever the rest of the policy says,
// including a policy that allows everything and the tenant's own rules.
func TestApprove_PolicyAlwaysAsks(t *testing.T) {
	allowAll := sandbox.PolicyFunc(func(context.Context, sandbox.Call) sandbox.Decision { return sandbox.Allow() })
	p := workflowPolicy(allowAll, nil, newSpecIndex())
	for _, class := range []sandbox.Class{sandbox.Write, sandbox.Read, sandbox.Compute} {
		d := p.Decide(context.Background(), sandbox.Call{Name: wfApprove, Class: class})
		if d.Verdict != sandbox.VerdictApprove || d.Reason == "" {
			t.Errorf("%s as %v = %+v, want an approval with a reason the script can read", wfApprove, class, d)
		}
	}
}
