package sandbox

import (
	"sync"
	"time"

	"github.com/mind-vm/goja"
)

// execClock is the per-execution wall-clock budget. It exists as its own
// type, rather than a bare time.AfterFunc, because the budget has to stop
// while a person is being asked something: a human answering an approval
// prompt is not the script running, and charging their thinking time to the
// script turned a slow "yes" into "execution timeout exceeded".
//
// The timer callback runs on its own goroutine and can fire at the same
// moment pause() stops it (Stop does not wait for a callback already
// started). The generation counter, checked under the mutex, makes such a
// late callback a no-op instead of an interrupt of a script that is, by then,
// merely waiting.
type execClock struct {
	rt *goja.Runtime

	mu        sync.Mutex
	timer     *time.Timer
	deadline  time.Time
	remaining time.Duration // valid while paused
	paused    bool
	gen       uint64
}

func startExecClock(rt *goja.Runtime, d time.Duration) *execClock {
	c := &execClock{rt: rt}
	c.mu.Lock()
	c.arm(d)
	c.mu.Unlock()
	return c
}

// arm starts the timer for d. c.mu must be held.
func (c *execClock) arm(d time.Duration) {
	c.gen++
	gen := c.gen
	c.deadline = time.Now().Add(d)
	c.timer = time.AfterFunc(d, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.gen != gen {
			return
		}
		c.rt.Interrupt("execution timeout exceeded")
	})
}

// stop ends the clock for good; no interrupt can follow it.
func (c *execClock) stop() {
	c.mu.Lock()
	c.gen++
	if c.timer != nil {
		c.timer.Stop()
	}
	c.mu.Unlock()
}

// pause stops the timer and remembers what was left. It reports whether it
// did, so only the caller that paused resumes (WhileWaiting may nest).
func (c *execClock) pause() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.paused {
		return false
	}
	c.gen++
	c.timer.Stop()
	c.remaining = time.Until(c.deadline)
	if c.remaining < 0 {
		c.remaining = 0
	}
	c.paused = true
	return true
}

func (c *execClock) resume() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.paused = false
	c.arm(c.remaining)
}
