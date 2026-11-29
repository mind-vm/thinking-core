package sandbox

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// slowAnswer replies after a delay.
type slowAnswer struct {
	delay   time.Duration
	started chan struct{}
}

func (a *slowAnswer) Request(InputRequestData) (any, error) {
	if a.started != nil {
		close(a.started)
	}
	time.Sleep(a.delay)
	return true, nil
}

func TestExecTimeoutDoesNotRunWhileAHumanIsAsked(t *testing.T) {
	s := New(InputPack(&slowAnswer{delay: 300 * time.Millisecond}))
	s.SetExecTimeout(100 * time.Millisecond)

	out, err := s.Execute(`ask({type: "confirm", message: "ok?"}) ? "yes" : "no"`)
	if err != nil || out != "yes" {
		t.Fatalf("out=%q err=%v: a 300ms answer under a 100ms exec timeout must not time the script out", out, err)
	}

	// The turn variant shares the clock.
	logs, _, err := s.ExecuteTurnContext(context.Background(), `log(ask({type: "confirm", message: "ok?"}))`, nil)
	if err != nil || logs != "true" {
		t.Fatalf("turn: logs=%q err=%v", logs, err)
	}
}

func TestExecTimeoutKeepsTheRemainingBudgetAfterTheWait(t *testing.T) {
	s := New(InputPack(&slowAnswer{delay: 300 * time.Millisecond}))
	s.SetExecTimeout(400 * time.Millisecond)

	start := time.Now()
	_, err := s.Execute(`ask({type: "confirm", message: "ok?"}); while (true) {}`)
	took := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "execution timeout exceeded") {
		t.Fatalf("a script spinning after the wait must still be interrupted, got %v", err)
	}
	// 300ms wait + ~400ms of script time.
	if took < 650*time.Millisecond || took > 1500*time.Millisecond {
		t.Errorf("took %s, want about 700ms (wait + the 400ms budget)", took)
	}
}

func TestExecTimeoutBudgetSpentBeforeTheWaitIsNotRefunded(t *testing.T) {
	s := New(InputPack(&slowAnswer{delay: 100 * time.Millisecond}))
	s.SetExecTimeout(300 * time.Millisecond)

	start := time.Now()
	_, err := s.Execute(`
		var t0 = Date.now(); while (Date.now() - t0 < 200) {}
		ask({type: "confirm", message: "ok?"});
		while (true) {}`)
	took := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "execution timeout exceeded") {
		t.Fatalf("got %v", err)
	}
	// 200ms spent + 100ms wait + 100ms left = ~400ms, not a fresh 300 after.
	if took < 350*time.Millisecond || took > 900*time.Millisecond {
		t.Errorf("took %s, want about 400ms", took)
	}
}

func TestContextCancelInterruptsDuringTheWait(t *testing.T) {
	started := make(chan struct{})
	s := New(InputPack(&slowAnswer{delay: 300 * time.Millisecond, started: started}))
	s.SetExecTimeout(10 * time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, _, err := s.ExecuteTurnContext(ctx, `ask({type: "confirm", message: "ok?"}); while (true) {}`, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	// The ctx watcher is independent of the paused clock: the turn ends when
	// the blocking requester returns, never at the 10s exec timeout.
	if time.Since(start) > 2*time.Second {
		t.Errorf("took %s: cancellation waited on the exec timeout", time.Since(start))
	}
}

func TestWhileWaitingOutsideAnExecutionJustRuns(t *testing.T) {
	s := New()
	ran := false
	if err := s.WhileWaiting(func() error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
}

// Hammers pause/resume against the timer callback; meant for -race.
func TestExecClockPauseRacesTheTimer(t *testing.T) {
	s := New()
	for i := 0; i < 200; i++ {
		c := startExecClock(s.runtime, time.Millisecond)
		time.Sleep(time.Millisecond)
		if c.pause() {
			c.resume()
		}
		c.stop()
		s.runtime.ClearInterrupt()
	}
}
