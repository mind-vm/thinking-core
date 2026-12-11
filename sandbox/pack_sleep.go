package sandbox

import (
	"fmt"
	"math"
	"time"
)

const (
	// maxSleepMs is thirty days: a wait longer than that is a schedule, not
	// a sleep, and a typo'd unit (microseconds as ms) should fail loudly.
	maxSleepMs = 30 * 24 * 60 * 60 * 1000
	// inlineSleepMs is the longest wait done in-process. Suspending costs a
	// re-run of the script from the top, which is not worth it for a pause
	// that a goroutine can simply sit through.
	inlineSleepMs = 1000
)

// SleepPack gives scripts sleep(ms). It is a pack of its own rather than a
// core primitive: waiting only makes sense on a host that can resume a
// suspended run (a workflow engine), and the core prompt is kept minimal, so
// a host that cannot wait never advertises it to the model.
//
// A wait of a second or less happens in the process. Longer, the script is
// suspended with a SleepPayload and re-run when the host reports the wake-up;
// there it returns at once and the script's clock has moved on.
func SleepPack() Pack {
	return Pack{
		Name:        "sleep",
		Description: "Wait for a duration",
		Prompt: `// --- Waiting ---

/** Wait ms milliseconds. Long waits are fine: the script is suspended and costs nothing while it waits, then continues after the call. */
declare function sleep(ms: number): void;`,
		HelpEntries: map[string]string{
			"sleep": `sleep(ms) — Wait ms milliseconds, then continue.
  ms: 0 to 30 days. Long waits are fine; nothing is held while waiting.
  Example: sleep(60 * 60 * 1000); // an hour later
  log(Date.now()) // the clock has moved on`,
		},
		Funcs: []FuncSpec{{
			Name:  "sleep",
			Class: Compute,
			Validate: func(c Call) error {
				_, err := sleepMs(c)
				return err
			},
			Handler: func(c Call) (any, error) {
				ms, err := sleepMs(c)
				if err != nil {
					return nil, err
				}
				if r, ok := c.Resolved(); ok && r.Kind == "woke" {
					return nil, nil
				}
				s := c.Sandbox()
				if ms <= inlineSleepMs {
					return nil, s.sleepInline(c, time.Duration(ms)*time.Millisecond)
				}
				return nil, Suspend(SuspendSleep, SleepPayload{
					Ms:    ms,
					Until: time.Now().Add(time.Duration(ms) * time.Millisecond),
				})
			},
		}},
	}
}

func sleepMs(c Call) (int64, error) {
	f := float64(c.Int(0, -1))
	if v, ok := c.arg(0).(float64); ok {
		f = v
	}
	if c.arg(0) == nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > maxSleepMs {
		return 0, fmt.Errorf("sleep: ms must be a number from 0 to %d (30 days), got %v", int64(maxSleepMs), c.arg(0))
	}
	return int64(f), nil
}

// sleepInline waits d with the exec budget paused (waiting is not the script
// running), ending early when the run's context does, and moves the pinned
// clock by d so a re-run sees the same elapsed time.
func (s *Sandbox) sleepInline(c Call, d time.Duration) error {
	before := s.virtualNow()
	err := s.WhileWaiting(func() error {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
			return nil
		case <-c.Context().Done():
			return c.Context().Err()
		}
	})
	if err != nil {
		return err
	}
	s.advanceClock(before.Add(d))
	return nil
}
