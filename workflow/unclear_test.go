package workflow

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

func unrepeatable(rec *recorder) func(*Options) {
	return func(o *Options) {
		ef := notifyEffect(rec)
		ef.Unrepeatable = true
		o.Effects = map[string]Effect{"notify": ef}
	}
}

// queued is an instance whose one delivery is committed and not yet tried.
func queued(t *testing.T, rec *recorder, script string) (*rig, Agent) {
	t.Helper()
	r, _ := effectRig(t, rec, unrepeatable(rec), fakellm.Script(script))
	r.defineAllowing("a", []string{"notify"}, []string{"notify"})
	ag := r.start("a", "go")
	if out, err := r.eng.runPhase(context.Background(), nil, ag.ID, true); err != nil || out != outContinue {
		t.Fatalf("think = %v, %v", out, err)
	}
	if out, err := r.eng.runPhase(context.Background(), nil, ag.ID, false); err != nil || out != outFinished {
		t.Fatalf("act = %v, %v", out, err)
	}
	return r, ag
}

const notifyAndWait = `notify("bob@x"); sleep(3600000); answer("up")`

func (r *rig) effect(id string) EffectRecord {
	r.t.Helper()
	list, err := r.eng.EffectsPage(context.Background(), r.tenant.ID, "", "", 0)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, e := range list {
		if e.AgentID == id {
			return e
		}
	}
	r.t.Fatalf("no delivery of %s in %+v", id, list)
	return EffectRecord{}
}

// An error that does not say that nothing happened is not tried again.
func TestUnrepeatable_AnUnknownOutcomeIsNotRepeated(t *testing.T) {
	for name, fail := range map[string]error{
		"error": errors.New("connection lost after DATA"),
		"panic": nil,
	} {
		t.Run(name, func(t *testing.T) {
			rec := &recorder{fail: func(int) error {
				if fail == nil {
					panic("bug")
				}
				return fail
			}}
			r, ag := queued(t, rec, notifyAndWait)
			r.run()
			r.waitOutbox(ag.ID, EffectUnclear)
			time.Sleep(200 * time.Millisecond) // ten times the retry's wait
			if n := rec.count(); n != 1 {
				t.Errorf("%d attempts, want 1", n)
			}
			if n := r.eventCount(ag.ID, "effect_unclear"); n != 1 {
				t.Errorf("%d effect_unclear events, want 1", n)
			}
			if n := r.eventCount(ag.ID, "effect_failed"); n != 0 {
				t.Errorf("%d effect_failed events: unclear is not failed", n)
			}
		})
	}
}

func TestUnrepeatable_WhatCertainlyDidNotHappenIsTriedAgain(t *testing.T) {
	rec := &recorder{fail: func(n int) error {
		if n < 3 {
			return NotPerformed(errors.New("connection refused"))
		}
		return nil
	}}
	r, ag := queued(t, rec, notifyAndWait)
	r.run()
	if row := r.waitOutbox(ag.ID, EffectDelivered); row.Attempts != 3 {
		t.Errorf("attempts = %d, want 3", row.Attempts)
	}
}

func TestUnrepeatable_APermanentErrorIsAFailure(t *testing.T) {
	rec := &recorder{fail: func(int) error { return Permanent(errors.New("no such mailbox")) }}
	r, ag := queued(t, rec, notifyAndWait)
	r.run()
	r.waitOutbox(ag.ID, EffectFailed)
}

// The worker died in the middle: its attempt is committed, its outcome is not.
// Whoever finds the row, the rescued job or the sweep, must not send again.
func TestUnrepeatable_ACrashDuringTheDeliveryIsUnclear(t *testing.T) {
	crash := func(r *rig, ag Agent) {
		if _, err := r.pool.Exec(context.Background(),
			`UPDATE outbox SET attempts = 1, attempt_started_at = now(), created_at = now() - interval '1 hour' WHERE agent_id = $1`, ag.ID); err != nil {
			r.t.Fatal(err)
		}
	}
	t.Run("job", func(t *testing.T) {
		rec := &recorder{}
		r, ag := queued(t, rec, notifyAndWait)
		crash(r, ag)
		r.run()
		r.waitOutbox(ag.ID, EffectUnclear)
		if n := rec.count(); n != 0 {
			t.Errorf("delivered %d times after the crash", n)
		}
	})
	t.Run("sweep", func(t *testing.T) {
		rec := &recorder{}
		r, ag := queued(t, rec, notifyAndWait)
		crash(r, ag)
		ctx := context.Background()
		if _, err := r.pool.Exec(ctx, `DELETE FROM river_job WHERE kind = 'outbox_effect'`); err != nil {
			t.Fatal(err)
		}
		if n, err := r.eng.sweepOutbox(ctx); err != nil || n != 0 {
			t.Fatalf("sweep queued %d, %v", n, err)
		}
		if got := r.effect(ag.ID); got.Status != EffectUnclear || got.StartedAt == nil {
			t.Errorf("after the sweep: %+v", got)
		}
	})
}

func TestUnrepeatable_APersonDecides(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		outcome  EffectOutcome
		status   string
		attempts int
	}{
		{EffectPerformed, EffectDelivered, 1},
		{EffectRetry, EffectDelivered, 2},
		{EffectAbandon, EffectCancelled, 1},
	} {
		t.Run(string(tc.outcome), func(t *testing.T) {
			rec := &recorder{fail: func(n int) error {
				if n == 1 {
					return errors.New("no answer")
				}
				return nil
			}}
			r, ag := queued(t, rec, notifyAndWait)
			r.run()
			r.waitOutbox(ag.ID, EffectUnclear)
			// The job that found out has to be over, or its successor is taken
			// for a duplicate and waits for the sweep.
			eventually(t, "the job to end", wait, func() bool {
				return r.count(`SELECT count(*) FROM river_job j WHERE kind = 'outbox_effect' AND `+liveJob) == 0
			})
			id := r.effect(ag.ID).ID
			d := EffectDecision{Outcome: tc.outcome, Reason: "asked the customer", Actor: Actor{Name: "ada", Roles: []string{"stranger"}}}
			if err := r.eng.ResolveEffect(ctx, r.tenant.ID, id, d); !errors.Is(err, ErrForbidden) {
				t.Fatalf("a stranger decides: %v", err)
			}
			d.Actor.Roles = []string{defaultApproverRole}
			if err := r.eng.ResolveEffect(ctx, r.tenant.ID, id, d); err != nil {
				t.Fatal(err)
			}
			if row := r.waitOutbox(ag.ID, tc.status); row.Attempts != tc.attempts || rec.count() != tc.attempts {
				t.Errorf("row %+v, %d deliveries, want %d", row, rec.count(), tc.attempts)
			}
			if got := r.effect(ag.ID); got.Decision != tc.outcome || got.DecidedBy != "ada" || got.DecisionReason != "asked the customer" || got.DecidedAt == nil {
				t.Errorf("the record of the decision: %+v", got)
			}
			if err := r.eng.ResolveEffect(ctx, r.tenant.ID, id, d); !errors.Is(err, ErrState) {
				t.Errorf("decided twice: %v", err)
			}
			if n := r.eventCount(ag.ID, "effect_resolved"); n != 1 {
				t.Errorf("%d effect_resolved events", n)
			}
		})
	}
}

// The second round can be unclear as well, and asks again.
func TestUnrepeatable_ARetryCanBeUnclearAgain(t *testing.T) {
	rec := &recorder{fail: func(int) error { return errors.New("no answer") }}
	r, ag := queued(t, rec, notifyAndWait)
	r.run()
	r.waitOutbox(ag.ID, EffectUnclear)
	eventually(t, "the job to end", wait, func() bool {
		return r.count(`SELECT count(*) FROM river_job j WHERE kind = 'outbox_effect' AND `+liveJob) == 0
	})
	if err := r.eng.ResolveEffect(context.Background(), r.tenant.ID, r.effect(ag.ID).ID,
		EffectDecision{Outcome: EffectRetry, Actor: Actor{Name: "t", Admin: true}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the second attempt to be unclear", wait, func() bool {
		row := r.outbox(ag.ID)[0]
		return row.Status == EffectUnclear && row.Attempts == 2
	})
}

// The receiver of an attempt that was given up on answers after all: that is
// the answer, and it is not a second delivery.
func TestUnrepeatable_ALateYesWins(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	rec := &recorder{fail: func(int) error {
		close(started)
		<-release
		return nil
	}}
	r, ag := queued(t, rec, notifyAndWait)
	r.run()
	<-started
	if err := r.eng.settleInterrupted(context.Background(), r.effect(ag.ID).ID); err != nil {
		t.Fatal(err)
	}
	r.waitOutbox(ag.ID, EffectUnclear)
	close(release)
	r.waitOutbox(ag.ID, EffectDelivered)
}

// A hard kill takes back what has not begun. What has begun may have happened.
func TestUnrepeatable_AHardKillDoesNotHideAnAttempt(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	rec := &recorder{fail: func(int) error {
		close(started)
		<-release
		return errors.New("aborted")
	}}
	r, ag := queued(t, rec, notifyAndWait)
	r.run()
	<-started
	if err := r.eng.Kill(context.Background(), r.tenant.ID, ag.ID, true); err != nil {
		t.Fatal(err)
	}
	close(release)
	r.waitOutbox(ag.ID, EffectUnclear)
}

func TestResolveEffect_RefusesWhatIsNotUnclear(t *testing.T) {
	rec := &recorder{}
	r, ag := queued(t, rec, notifyAndWait)
	ctx, admin, id := context.Background(), Actor{Name: "t", Admin: true}, r.effect(ag.ID).ID
	if err := r.eng.ResolveEffect(ctx, r.tenant.ID, id, EffectDecision{Outcome: EffectRetry, Actor: admin}); !errors.Is(err, ErrState) {
		t.Errorf("a pending delivery: %v", err)
	}
	if err := r.eng.ResolveEffect(ctx, r.tenant.ID, id, EffectDecision{Outcome: "maybe", Actor: admin}); !errors.Is(err, ErrInvalid) {
		t.Errorf("an unknown outcome: %v", err)
	}
	other := "00000000-0000-4000-8000-000000000000"
	if err := r.eng.ResolveEffect(ctx, other, id, EffectDecision{Outcome: EffectRetry, Actor: admin}); !errors.Is(err, ErrNotFound) {
		t.Errorf("another tenant: %v", err)
	}
}
