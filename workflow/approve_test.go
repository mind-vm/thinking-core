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

func TestApprove_Simulated(t *testing.T) {
	r := newSimRig(t)
	for _, tc := range []struct {
		file   string
		status string
		output string
	}{
		{"approve_granted.yaml", scenario.StatusCompleted, `{"ok":true}`},
		{"approve_denied.yaml", scenario.StatusCompleted, `{"ok":false}`},
		{"approve_expired.yaml", scenario.StatusCompleted, `{"ok":false}`},
		// Nobody answers: the run waits, as a real one would, and does not
		// default to a yes.
		{"approve_unanswered.yaml", scenario.StatusWaiting, ""},
		// The scenario answers as a role the question was not addressed to.
		{"approve_wrong_role.yaml", scenario.StatusWaiting, ""},
	} {
		t.Run(tc.file, func(t *testing.T) {
			res := wfRun(t, r, tc.file)
			if res.Status != tc.status || res.Expect == nil || !res.Expect.Passed {
				t.Fatalf("status %s failure %q expect %+v", res.Status, res.Failure, res.Expect)
			}
			if tc.output != "" && string(res.Output) != tc.output {
				t.Fatalf("output = %s, want %s", res.Output, tc.output)
			}
			if len(res.Approvals) != 1 || res.Approvals[0].Call != "approve:finance" || len(res.Approvals[0].Roles) != 1 || res.Approvals[0].Roles[0] != "finance" {
				t.Fatalf("approvals = %+v: the role must come from the question, not the tenant's rules", res.Approvals)
			}
		})
	}
}

// The simulated expiry moves the script's clock by the question's own ttl,
// not by the engine's default.
func TestApprove_SimulatedExpiryUsesTheTTL(t *testing.T) {
	r := newSimRig(t)
	res := wfRun(t, r, "approve_expired.yaml")
	if d := res.Duration.SimulatedMs; d < 2*24*3600*1000 || d >= 3*24*3600*1000 {
		t.Fatalf("simulated duration %dms, want about the 2d ttl and not the default 72h", d)
	}
}

// The library maps the gate's refusal text to false, so a core that rewords
// it would turn every no into a throw. Both ways the gate refuses (a live no,
// and a denied resolution replayed on a re-run, which is what a person's no
// and an expiry are) must keep starting with the text the library matches.
func TestApprove_CoreDeclineMessageIsWhatTheLibraryExpects(t *testing.T) {
	const want = "wf.approve: the user declined this"
	if !strings.Contains(workflowLibJS, "'"+want+"'") {
		t.Fatalf("the library no longer matches %q", want)
	}
	newSB := func() *sandbox.Sandbox {
		sb := sandbox.New(sandbox.Pack{Name: "p", Funcs: []sandbox.FuncSpec{{
			Name: wfApprove, Class: sandbox.Write,
			Handler:  func(sandbox.Call) (any, error) { return true, nil },
			Simulate: func(sandbox.Call, *sandbox.SimState) (any, error) { return true, nil },
		}}})
		sb.SetPolicy(sandbox.PolicyFunc(func(context.Context, sandbox.Call) sandbox.Decision { return sandbox.Approve("ask") }))
		return sb
	}
	const code = `wf.approve("r", null, null)`

	live := newSB()
	live.SetGate(sandbox.GateConfig{Approvals: noApprovals{}})
	_, err := live.Execute(code)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("live no: %v; want it to contain %q", err, want)
	}

	replayed := newSB()
	replayed.SetGate(sandbox.GateConfig{Approvals: sandbox.SuspendingApprovals()})
	replayed.SetResolutionSets(map[int]sandbox.Resolution{0: {Kind: "denied", Reason: expiredReason}}, nil)
	_, err = replayed.Execute(code)
	if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), expiredReason) {
		t.Fatalf("replayed denial: %v; want it to contain %q and the reason", err, want)
	}
}

type noApprovals struct{}

func (noApprovals) RequestApproval(context.Context, sandbox.Call, string, string) (bool, error) {
	return false, nil
}
