package workflow

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

const handOverFlow = `
const r = review("sales", { body: input.body }, { edit: ["body"], ttl: ms("2d"), remind: ms("1d"), then: { role: "lead", ttl: ms("1d") }, postpone: ms("3d") });
return { ok: r.approved, body: r.data.body, expired: r.expired };`

// waitRig has a clock the test moves. The real timers are days away, so what
// is due is asked by hand and at the exact moment.
type waitRig struct {
	*rig
	skip atomic.Int64
}

func newWaitRig(t *testing.T) *waitRig {
	w := &waitRig{}
	w.rig = newRig(t, func(o *Options) { o.Now = func() time.Time { return time.Now().Add(time.Duration(w.skip.Load())) } })
	return w
}

func (w *waitRig) after(d time.Duration, id string) time.Time {
	w.t.Helper()
	w.skip.Add(int64(d))
	next, err := w.eng.runApprovalTimer(context.Background(), w.tenant.ID, id)
	if err != nil {
		w.t.Fatal(err)
	}
	return next
}

func (w *waitRig) postpone(id string, until time.Time, who Actor) error {
	return w.eng.PostponeApproval(context.Background(), w.tenant.ID, id, until, "waiting for the warehouse", who)
}

const day = 24 * time.Hour

func near(t *testing.T, what string, got, want time.Time) {
	t.Helper()
	if d := got.Sub(want); d < -time.Minute || d > time.Minute {
		t.Errorf("%s = %v, want about %v", what, got, want)
	}
}

func TestHandOver_RemindsThenAsksTheNextRoleThenExpires(t *testing.T) {
	w := newWaitRig(t)
	w.defineWorkflow("offer", handOverFlow)
	w.run()
	ag := w.startInstance("offer", `{"body":"x"}`)
	ap := w.waitApproval("pending")
	start := w.eng.now()

	near(t, "the first moment", w.after(0, ap.ID), start.Add(day))
	near(t, "after the reminder", w.after(day+time.Second, ap.ID), start.Add(2*day))
	if evs := w.eventTypes(ag.ID, "approval_reminder"); len(evs) != 1 || evs[0]["role"] != "sales" {
		t.Fatalf("reminders = %v", evs)
	}
	w.after(time.Hour, ap.ID) // a second timer has nothing to say
	if n := w.eventCount(ag.ID, "approval_reminder"); n != 1 {
		t.Errorf("%d reminders", n)
	}

	near(t, "the new deadline", w.after(day, ap.ID), w.eng.now().Add(day))
	got := w.onlyApproval("pending")
	if got.ID != ap.ID || got.Role != "lead" || !slices.Equal(got.Roles, []string{"sales", "lead"}) {
		t.Fatalf("handed over = role %s of %v", got.Role, got.Roles)
	}
	if evs := w.eventTypes(ag.ID, "approval_handed_over"); len(evs) != 1 || evs[0]["from"] != "sales" || evs[0]["role"] != "lead" {
		t.Fatalf("events = %v", evs)
	}
	st, err := w.eng.FlowState(context.Background(), w.tenant.ID, ag.ID)
	if err != nil || !strings.Contains(st.Nodes["/approval:sales"].Message, "lead") {
		t.Errorf("the diagram does not say who is asked now: %+v %v", st.Nodes, err)
	}

	if next := w.after(day+time.Second, ap.ID); !next.IsZero() {
		t.Errorf("a timer is left: %v", next)
	}
	w.wantOutput(ag, `{"ok":false,"body":"x","expired":true}`)
}

// Whoever was asked first knows the matter best: their late answer counts.
func TestHandOver_TheFirstRoleMayStillAnswer(t *testing.T) {
	for _, who := range []string{"sales", "lead", "stranger"} {
		w := newWaitRig(t)
		w.defineWorkflow("offer", handOverFlow)
		w.run()
		ag := w.startInstance("offer", `{"body":"x"}`)
		ap := w.waitApproval("pending")
		lead := Actor{Name: "lea", Roles: []string{"lead"}}
		if err := w.eng.Decide(context.Background(), w.tenant.ID, ap.ID, Decision{Approve: true, Actor: lead}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("lead decided before being asked: %v", err)
		}
		w.after(2*day+time.Second, ap.ID)
		err := w.eng.Decide(context.Background(), w.tenant.ID, ap.ID, Decision{Approve: true, Edits: edits(`{"body":"y"}`), Actor: Actor{Name: "a", Roles: []string{who}}})
		if who == "stranger" {
			if !errors.Is(err, ErrForbidden) {
				t.Errorf("a stranger decided: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", who, err)
		}
		w.wantOutput(ag, `{"ok":true,"body":"y","expired":false}`)
	}
}

func TestPostpone_MovesTheDeadlineUpToTheLimit(t *testing.T) {
	w := newWaitRig(t)
	w.defineWorkflow("offer", handOverFlow)
	w.run()
	ag := w.startInstance("offer", `{"body":"x"}`)
	ap := w.waitApproval("pending")
	end := ap.ExpiresAt
	if ap.PostponableUntil == nil {
		t.Fatal("the person is not told how far they may postpone")
	}
	near(t, "the latest", *ap.PostponableUntil, end.Add(3*day))

	if err := w.postpone(ap.ID, end.Add(day), Actor{Name: "nora"}); !errors.Is(err, ErrForbidden) {
		t.Errorf("a stranger postponed: %v", err)
	}
	if err := w.postpone(ap.ID, end.Add(-time.Hour), salesperson); !errors.Is(err, ErrInvalid) {
		t.Errorf("postponed to an earlier time: %v", err)
	}
	if err := w.postpone(ap.ID, end.Add(2*day), salesperson); err != nil {
		t.Fatal(err)
	}
	// All postponements count together.
	if err := w.postpone(ap.ID, end.Add(3*day+time.Hour), salesperson); !errors.Is(err, ErrInvalid) {
		t.Errorf("past the limit: %v", err)
	}
	// The reminder keeps its distance, and the old deadline means nothing.
	near(t, "the reminder", w.after(0, ap.ID), end.Add(day))
	near(t, "at the old deadline", w.after(2*day+time.Second, ap.ID), end.Add(day))
	if got := w.onlyApproval("pending"); got.Role != "sales" {
		t.Fatal("handed over at the old deadline")
	}
	w.after(2*day, ap.ID)
	if got := w.onlyApproval("pending"); got.Role != "lead" || !got.PostponableUntil.After(got.ExpiresAt) {
		t.Fatalf("after the new deadline: %+v", got)
	}
	if evs := w.eventTypes(ag.ID, "approval_postponed"); len(evs) != 1 || evs[0]["by"] != "sam" || evs[0]["reason"] != "waiting for the warehouse" {
		t.Errorf("events = %v", evs)
	}
}

// Without a limit in the script it is the deadline once more, also for a
// question of the policy, which has no script to say it; "0" forbids it.
func TestPostpone_TheLimitWithoutAWord(t *testing.T) {
	w := newWaitRig(t)
	w.defineWorkflow("a", `return approve("sales", null, { ttl: ms("2d") });`)
	w.defineWorkflow("b", `return approve("sales", null, { ttl: ms("2d"), postpone: 0 });`)
	w.run()
	w.startInstance("a", `null`)
	ap := w.waitApproval("pending")
	if err := w.postpone(ap.ID, ap.ExpiresAt.Add(2*day+time.Minute), salesperson); !errors.Is(err, ErrInvalid) {
		t.Errorf("over the deadline once more: %v", err)
	}
	if err := w.postpone(ap.ID, ap.ExpiresAt.Add(2*day), salesperson); err != nil {
		t.Error(err)
	}
	if err := w.decide(ap.ID, true, salesperson); err != nil {
		t.Fatal(err)
	}
	if err := w.postpone(ap.ID, ap.ExpiresAt.Add(3*day), salesperson); !errors.Is(err, ErrState) {
		t.Errorf("postponed after the answer: %v", err)
	}
	w.startInstance("b", `null`)
	ap = w.waitApproval("pending")
	if err := w.postpone(ap.ID, ap.ExpiresAt.Add(time.Second), salesperson); !errors.Is(err, ErrInvalid) || ap.PostponableUntil != nil {
		t.Errorf("postponed although the script forbids it: %v, %v", err, ap.PostponableUntil)
	}
}

// The timers for real, once: one job carries the question through all of it.
func TestHandOver_WithRealTimers(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("pay", `return approve("finance", { a: 1 }, { ttl: 1000, then: [{ role: "lead", ttl: 1000 }] });`)
	r.run()
	ag := r.startInstance("pay", `null`)
	r.wantOutput(ag, `false`)
	if n := r.eventCount(ag.ID, "approval_handed_over"); n != 1 {
		t.Errorf("%d hand-overs", n)
	}
}

// A reminder that comes as late as the deadline is not sent: the question goes
// on to the next role in the same moment.
func TestHandOver_NoReminderAfterTheDeadline(t *testing.T) {
	w := newWaitRig(t)
	w.defineWorkflow("offer", handOverFlow)
	w.run()
	ag := w.startInstance("offer", `{"body":"x"}`)
	w.after(2*day+time.Second, w.waitApproval("pending").ID)
	if a, b := w.eventCount(ag.ID, "approval_reminder"), w.eventCount(ag.ID, "approval_handed_over"); a != 0 || b != 1 {
		t.Errorf("%d reminders, %d hand-overs", a, b)
	}
}

func TestHandOver_BadPlansFailTheInstance(t *testing.T) {
	r := newRig(t, nil)
	r.run()
	for opts, want := range map[string]string{
		`{ ttl: 1000, remind: 1000 }`:                            "before the deadline",
		`{ then: { role: "lead" } }`:                             "ttl in then",
		`{ then: "lead" }`:                                       "who is asked next",
		`{ then: { role: "sales", ttl: 1000 } }`:                 "asked before",
		`{ then: { role: "lead", ttl: 1000, until: 1 } }`:        "until",
		`{ postpone: -1 }`:                                       "postpone",
		`{ then: ["a","b","c","d","e","f"] }`:                    "over the 5",
		`{ then: { role: "le ad", ttl: 1000 }, remind: "1min" }`: "",
	} {
		for _, fn := range []string{"approve", "review"} {
			r.defineWorkflow("bad", `return `+fn+`("sales", { a: 1 }, `+opts+`);`)
			got := r.waitStatus(r.startInstance("bad", `null`).ID, StatusFailed, wait)
			if !strings.Contains(got.Failure, want) {
				t.Errorf("%s %s: %q, want %q", fn, opts, got.Failure, want)
			}
		}
	}
	if n := r.count(`SELECT count(*) FROM approvals`); n != 0 {
		t.Errorf("%d questions were asked", n)
	}
}

func TestHandOver_SimulatedAndReplayed(t *testing.T) {
	r := newSimRig(t)
	sc := loadSim(t, "review_edited.yaml")
	sc.Expect = nil
	def := draftOf(t, sc)
	def.Code = `const r = review("sales", { a: 1 }, { ttl: ms("2d"), then: { role: "lead", ttl: ms("1d") } }); return [r.approved, r.expired];`
	run := func(answers ...scenario.ApprovalAnswer) scenario.Result {
		sc.Answers.Approvals["review:sales"] = scenario.ApprovalAnswers{Each: answers}
		return r.one(sc, def, "")
	}
	expire := scenario.ApprovalAnswer{Decision: "expire"}
	yes := scenario.ApprovalAnswer{Decision: "approve", Role: "lead"}
	if res := run(expire, yes); string(res.Output) != `[true,false]` || res.Duration.SimulatedMs != (2*day).Milliseconds() || len(res.Approvals) != 2 {
		t.Errorf("lead says yes: %s after %dms, %+v", res.Output, res.Duration.SimulatedMs, res.Approvals)
	}
	if res := run(expire, expire); string(res.Output) != `[false,true]` || res.Duration.SimulatedMs != (3*day).Milliseconds() {
		t.Errorf("nobody answers: %s after %dms", res.Output, res.Duration.SimulatedMs)
	}
	if res := run(yes); res.Status != scenario.StatusWaiting {
		t.Errorf("lead was not asked yet: %s", res.Status)
	}
	if res := run(expire); res.Status != scenario.StatusWaiting || !slices.Contains(res.WaitingFor.Roles, "lead") {
		t.Errorf("waits for lead: %s %+v", res.Status, res.WaitingFor)
	}

	w := &waitRig{}
	a := newReplayAPI(t, nil, func(o *Options) { o.Now = func() time.Time { return time.Now().Add(time.Duration(w.skip.Load())) } })
	w.rig = a.rig
	w.defineWorkflow("offer", handOverFlow)
	w.run()
	ag := w.startInstance("offer", `{"body":"x"}`)
	ap := w.waitApproval("pending")
	w.after(2*day+time.Second, ap.ID)
	if err := w.decide(ap.ID, true, Actor{Name: "lea", Roles: []string{"lead"}}); err != nil {
		t.Fatal(err)
	}
	w.waitStatus(ag.ID, StatusCompleted, wait)
	res := onlyRun(t, a.awaitReplay(a.mustReplay(replayOf("offer"), ag.ID).ID))
	if res.Replay == nil || res.Replay.Divergence != nil || res.Diff == nil || res.Diff.OutputSame == nil || !*res.Diff.OutputSame {
		t.Errorf("replayed: %s %s waiting %+v output %s", res.Status, res.Failure, res.WaitingFor, res.Output)
	}
}
