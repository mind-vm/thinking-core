package workflow

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

func unfinished(r *rig, id string) int {
	r.t.Helper()
	return r.count(`SELECT unfinished_phases FROM agents WHERE id = $1`, id)
}

// An agent whose earlier phases each killed a worker is failed before it can
// kill another: the handler (the model call) must not run at all.
func TestAgentThatKeptKillingWorkersIsFailedWithoutRunning(t *testing.T) {
	r := newRig(t, nil, fakellm.Script(`answer("never")`))
	r.define("d", nil, Limits{})
	a := r.start("d", "hi")
	if _, err := r.pool.Exec(context.Background(), `UPDATE agents SET unfinished_phases = 3 WHERE id = $1`, a.ID); err != nil {
		t.Fatal(err)
	}
	r.run()
	got := r.waitStatus(a.ID, StatusFailed, 20*time.Second)
	if !strings.Contains(got.Failure, "worker stopped 3 times") {
		t.Errorf("failure = %q, want it to name the crashes", got.Failure)
	}
	if n := len(r.llm.Requests()); n != 0 {
		t.Errorf("the model was called %d times; the phase must not run", n)
	}
	eventually(t, "the job to be completed", 10*time.Second, func() bool {
		return r.count(`SELECT count(*) FROM river_job WHERE kind = 'agent_phase' AND state NOT IN ('completed','discarded')`) == 0
	})
}

// Fewer deaths than the limit still run, and a normal completion leaves 0.
func TestAgentBelowTheCrashLimitRunsAndClearsTheCounter(t *testing.T) {
	r := newRig(t, nil, fakellm.Script(`answer("ok")`))
	r.define("d", nil, Limits{})
	a := r.start("d", "hi")
	if _, err := r.pool.Exec(context.Background(), `UPDATE agents SET unfinished_phases = 2 WHERE id = $1`, a.ID); err != nil {
		t.Fatal(err)
	}
	r.run()
	r.waitStatus(a.ID, StatusCompleted, 20*time.Second)
	if n := unfinished(r, a.ID); n != 0 {
		t.Errorf("unfinished_phases = %d after a committed phase, want 0", n)
	}
}

// A dropped phase (here a model error that is retried) is not a death.
func TestRetriedPhaseDoesNotCountAsACrash(t *testing.T) {
	r := newRig(t, nil, fakellm.Fail, fakellm.Script(`answer("ok")`))
	r.define("d", nil, Limits{})
	a := r.start("d", "hi")
	r.run()
	r.waitStatus(a.ID, StatusCompleted, 30*time.Second)
	if n := len(r.llm.Requests()); n != 2 {
		t.Fatalf("model got %d requests, want 2: the first phase must have been dropped and retried", n)
	}
	if n := unfinished(r, a.ID); n != 0 {
		t.Errorf("unfinished_phases = %d after a retried phase, want 0", n)
	}
}

// The counter never goes below zero and an increment of a fenced agent is
// refused, so a restart or kill cannot be misread as a crash.
func TestEnterPhaseIsFencedByEpochAndLeaveStopsAtZero(t *testing.T) {
	r := newRig(t, nil)
	r.define("d", nil, Limits{})
	a := r.start("d", "hi")
	ctx := context.Background()
	if n, ok, err := r.eng.enterPhase(ctx, a); err != nil || !ok || n != 1 {
		t.Fatalf("enterPhase = %d, %v, %v; want 1, true, nil", n, ok, err)
	}
	stale := a
	stale.Epoch = a.Epoch + 1
	if _, ok, err := r.eng.enterPhase(ctx, stale); err != nil || ok {
		t.Fatalf("enterPhase on a stale epoch: ok=%v err=%v; want ok false", ok, err)
	}
	r.eng.leavePhase(ctx, a.ID)
	r.eng.leavePhase(ctx, a.ID)
	if n := unfinished(r, a.ID); n != 0 {
		t.Fatalf("unfinished_phases = %d, want 0 (never negative)", n)
	}
}
