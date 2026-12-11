package workflow

import (
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

// River's own default is an hour, which would leave an agent whose worker
// died mid-phase stalled for that long, because the sweep counts a running
// job as live. The engine ties the rescue horizon to its own job cap.
func TestRescueStuckJobsAfterDefaultsToJobTimeoutPlusAMinute(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Workers = 0; o.JobTimeout = 7 * time.Minute }, fakellm.Script("x"))
	if got, want := r.eng.opts.RescueStuckJobsAfter, 8*time.Minute; got != want {
		t.Fatalf("RescueStuckJobsAfter = %s, want %s", got, want)
	}
}

func TestRescueStuckJobsAfterMustExceedJobTimeout(t *testing.T) {
	pool := newRig(t, nil, "x").pool
	for _, d := range []time.Duration{time.Minute, 10 * time.Minute, -time.Second} {
		_, err := New(Options{Pool: pool, JobTimeout: 10 * time.Minute, RescueStuckJobsAfter: d})
		if err == nil {
			t.Errorf("RescueStuckJobsAfter %s with JobTimeout 10m was accepted; the job would be rescued while still running", d)
		}
	}
	if _, err := New(Options{Pool: pool, JobTimeout: 10 * time.Minute, RescueStuckJobsAfter: 11 * time.Minute}); err != nil {
		t.Errorf("a valid value was refused: %v", err)
	}
}
