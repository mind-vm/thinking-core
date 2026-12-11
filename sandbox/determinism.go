package sandbox

import (
	mathrand "math/rand"
	"math/rand/v2"
	"time"
)

// Determinism pins the two things a script reads that are not in its inputs:
// the clock and Math.random. A step's stored script is replayed whenever its
// result was lost (a crash, a suspended run picked up elsewhere), and a
// script that branched on Date.now() would otherwise take a different path
// the second time, which is exactly when a replayed side effect gets
// repeated or skipped.
type Determinism struct {
	// Start is what the first clock read returns. The loop stores it with
	// the step so every replay begins at the same instant.
	Start time.Time
	// Seed drives Math.random; the same seed yields the same sequence.
	Seed uint64
}

// SetDeterminism applies d to the next execution only and then forgets it:
// a pooled sandbox must not hand one run's frozen clock to the next. nil
// clears a pending one.
func (s *Sandbox) SetDeterminism(d *Determinism) {
	s.pendingDet = d
	if d != nil {
		s.clockBase = d.Start
	}
}

// installDeterminism swaps the runtime's sources for this execution and
// returns the undo. Time advances one millisecond per read, not per wall
// clock, so a `while (Date.now() - t < 50) {}` busy-wait still ends and a
// measured duration is positive yet identical on every replay.
func (s *Sandbox) installDeterminism() (restore func()) {
	d := s.pendingDet
	s.pendingDet = nil
	if d == nil {
		return func() {}
	}
	// The base and tick count live on the sandbox, not in this closure, so a
	// resolved wait can move the clock forward mid-script (advanceClock).
	s.detActive, s.detTicks = true, 0
	s.runtime.SetTimeSource(func() time.Time {
		t := s.clockBase.Add(time.Duration(s.detTicks) * time.Millisecond)
		s.detTicks++
		return t
	})
	r := rand.New(rand.NewPCG(d.Seed, d.Seed^0x9e3779b97f4a7c15))
	s.runtime.SetRandSource(r.Float64)
	return func() {
		s.runtime.SetTimeSource(time.Now)
		// goja's own defaults; a nil source would panic on the next Math.random.
		s.runtime.SetRandSource(mathrand.Float64)
		s.clockBase, s.detActive, s.detTicks = time.Time{}, false, 0
	}
}
