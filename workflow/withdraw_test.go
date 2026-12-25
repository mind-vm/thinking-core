package workflow

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

func (r *rig) withdraw(id string, who Actor) error {
	return r.eng.WithdrawApproval(context.Background(), r.tenant.ID, id, "called the customer", who)
}

var theApp = Actor{Name: "app", Admin: true}

func TestWithdraw_TheScriptGoesOnAsAfterANo(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("pay", approveFlow)
	r.defineWorkflow("offer", reviewFlow)
	r.run()

	ag := r.startInstance("pay", `{"id":"a"}`)
	ap := r.waitApproval("pending")
	if err := r.withdraw(ap.ID, Actor{Name: "nora"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a stranger withdrew it: %v", err)
	}
	if err := r.withdraw(ap.ID, theApp); err != nil {
		t.Fatal(err)
	}
	r.wantOutput(ag, `{"ok":false,"path":"refused"}`)
	if got := r.onlyApproval("withdrawn"); got.DecidedBy != "app" || got.DecisionReason != "called the customer" {
		t.Errorf("the record: %+v", got)
	}

	ag = r.startInstance("offer", `{"body":"x"}`)
	ap = r.waitApproval("pending")
	// Whoever may decide it may take it back.
	if err := r.withdraw(ap.ID, salesperson); err != nil {
		t.Fatal(err)
	}
	r.wantOutput(ag, `{"approved":false,"data":{"to":"ada@example.com","body":"x","n":5,"note":null},"edited":[],"expired":false,"withdrawn":true,"reason":"called the customer"}`)
	if evs := r.eventTypes(ag.ID, "approval_decided"); len(evs) != 1 || evs[0]["status"] != "withdrawn" {
		t.Errorf("events = %v", evs)
	}
}

// A yes has been acted on: taking the question back would only look as if it
// had not.
func TestWithdraw_NotAfterTheAnswer(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("pay", approveFlow)
	r.run()
	ag := r.startInstance("pay", `{"id":"a"}`)
	ap := r.waitApproval("pending")
	if err := r.decide(ap.ID, true, theApp); err != nil {
		t.Fatal(err)
	}
	if err := r.withdraw(ap.ID, theApp); !errors.Is(err, ErrState) || !strings.Contains(err.Error(), "approved") {
		t.Fatalf("withdrawn after a yes: %v", err)
	}
	r.wantOutput(ag, `{"ok":true,"path":"paid"}`)
}

func TestWithdraw_SimulatedAndReplayed(t *testing.T) {
	r := newSimRig(t)
	sc := loadSim(t, "review_edited.yaml")
	sc.Expect = nil
	sc.Answers.Approvals["review:sales"] = scenario.ApprovalAnswers{Repeat: true, Each: []scenario.ApprovalAnswer{{Decision: scenario.DecisionWithdraw, Reason: "called"}}}
	def := draftOf(t, sc)
	def.Code = `return review("sales", { a: 1 });`
	if err := sc.Validate(); err != nil {
		t.Fatal(err)
	}
	if res := r.one(sc, def, ""); !strings.Contains(string(res.Output), `"withdrawn":true`) || !strings.Contains(string(res.Output), `"reason":"called"`) {
		t.Errorf("simulated: %s %s %s", res.Status, res.Failure, res.Output)
	}
	sc = loadSim(t, "approve_granted.yaml")
	sc.Expect = nil
	sc.Answers.Approvals["approve:finance"] = scenario.ApprovalAnswers{Repeat: true, Each: []scenario.ApprovalAnswer{{Decision: scenario.DecisionWithdraw, Reason: "called"}}}
	if res := r.one(sc, draftOf(t, sc), ""); !sameJSON(string(res.Output), `{"ok":false}`) {
		t.Errorf("approve() simulated: %s %s %s", res.Status, res.Failure, res.Output)
	}

	a := newReplayAPI(t, nil, nil)
	a.defineWorkflow("offer", reviewFlow)
	a.run()
	ag := a.startInstance("offer", `{"body":"x"}`)
	if err := a.withdraw(a.waitApproval("pending").ID, theApp); err != nil {
		t.Fatal(err)
	}
	a.waitStatus(ag.ID, StatusCompleted, wait)
	res := onlyRun(t, a.awaitReplay(a.mustReplay(replayOf("offer"), ag.ID).ID))
	if res.Replay == nil || res.Replay.Divergence != nil || res.Diff == nil || res.Diff.OutputSame == nil || !*res.Diff.OutputSame {
		t.Errorf("replayed: %s %s output %s", res.Status, res.Failure, res.Output)
	}
}

func TestCancelEffect_BeforeTheFirstAttempt(t *testing.T) {
	ctx := context.Background()
	rec := &recorder{}
	r, ag := queued(t, rec, notifyAndWait)
	id := r.effect(ag.ID).ID
	if err := r.eng.CancelEffect(ctx, r.tenant.ID, id, "", Actor{Name: "nora", Roles: []string{"stranger"}}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a stranger cancels: %v", err)
	}
	if err := r.eng.CancelEffect(ctx, r.tenant.ID, id, "called the customer", theApp); err != nil {
		t.Fatal(err)
	}
	// Only now is there a worker: it finds the job and must not deliver.
	r.run()
	eventually(t, "the job to end", wait, func() bool {
		return r.count(`SELECT count(*) FROM river_job j WHERE kind = 'outbox_effect' AND `+liveJob) == 0
	})
	got := r.effect(ag.ID)
	if rec.count() != 0 || got.Status != EffectCancelled || got.Decision != EffectCancel || got.DecidedBy != "app" || got.DecisionReason != "called the customer" {
		t.Errorf("%d deliveries, record %+v", rec.count(), got)
	}
	if evs := r.eventTypes(ag.ID, "effect_resolved"); len(evs) != 1 || evs[0]["status"] != "cancel" {
		t.Errorf("events = %v", evs)
	}
	if err := r.eng.CancelEffect(ctx, r.tenant.ID, id, "", theApp); !errors.Is(err, ErrState) {
		t.Errorf("cancelled twice: %v", err)
	}
}

// Between two attempts nothing runs, but the first may have got through.
func TestCancelEffect_NotOnceItHasBegun(t *testing.T) {
	ctx := context.Background()
	r, ag := queued(t, &recorder{}, notifyAndWait)
	if _, err := r.pool.Exec(ctx, `UPDATE outbox SET attempts = 1 WHERE agent_id = $1`, ag.ID); err != nil {
		t.Fatal(err)
	}
	id := r.effect(ag.ID).ID
	if err := r.eng.CancelEffect(ctx, r.tenant.ID, id, "", theApp); !errors.Is(err, ErrState) || !strings.Contains(err.Error(), "begun") {
		t.Errorf("cancelled after an attempt: %v", err)
	}
	if err := r.eng.ResolveEffect(ctx, r.tenant.ID, id, EffectDecision{Outcome: EffectCancel, Actor: theApp}); !errors.Is(err, ErrInvalid) {
		t.Errorf("cancel is no answer to an unclear delivery: %v", err)
	}
}
