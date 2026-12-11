package sandbox

import (
	"context"
	"strings"
	"testing"
	"time"
)

const clockAndDice = `log(JSON.stringify([Date.now(), Date.now(), new Date().toISOString(), Math.random(), Math.random(), Math.random()]))`

func runDeterministic(t *testing.T, s *Sandbox, d *Determinism) string {
	t.Helper()
	s.SetDeterminism(d)
	logs, _, err := s.ExecuteTurnContext(context.Background(), clockAndDice, nil)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	return logs
}

func TestDeterminismRepeatsClockAndRandom(t *testing.T) {
	d := Determinism{Start: time.UnixMilli(1_700_000_000_000), Seed: 42}
	first := runDeterministic(t, New(), &d)
	// A second, pooled-style run on the same sandbox must match too: the
	// tick counter may not leak from one execution into the next.
	s := New()
	a, b := runDeterministic(t, s, &d), runDeterministic(t, s, &d)
	if first != a || a != b {
		t.Fatalf("re-runs differ:\n%s\n%s\n%s", first, a, b)
	}
	if !strings.Contains(first, "1700000000000") {
		t.Errorf("clock did not start at Start: %s", first)
	}
}

func TestDeterminismSeedChangesRandomOnly(t *testing.T) {
	s := New()
	a := runDeterministic(t, s, &Determinism{Start: time.UnixMilli(5), Seed: 1})
	b := runDeterministic(t, s, &Determinism{Start: time.UnixMilli(5), Seed: 2})
	if a == b {
		t.Fatalf("different seeds gave identical output: %s", a)
	}
}

func TestDeterminismClockAdvancesSoBusyWaitsEnd(t *testing.T) {
	s := New()
	s.SetDeterminism(&Determinism{Start: time.UnixMilli(1000), Seed: 1})
	_, _, err := s.ExecuteTurnContext(context.Background(),
		`const t = Date.now(); while (Date.now() - t < 50) {} log("done")`, nil)
	if err != nil {
		t.Fatalf("a busy-wait on a virtual clock must still end: %v", err)
	}
}

func TestDeterminismIsOneShotAndRestoresRealSources(t *testing.T) {
	s := New()
	runDeterministic(t, s, &Determinism{Start: time.UnixMilli(1000), Seed: 7})
	before := time.Now().UnixMilli()
	logs, _, err := s.ExecuteTurnContext(context.Background(), `log(Date.now())`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if logs == "1000" || logs == "1001" {
		t.Fatalf("determinism leaked into the next turn: %s", logs)
	}
	var got int64
	for _, r := range logs {
		got = got*10 + int64(r-'0')
	}
	if got < before {
		t.Errorf("real clock not restored: %d < %d", got, before)
	}
}

func TestCallEventCarriesSessionSeq(t *testing.T) {
	s := gateSandbox(t, nil, FuncSpec{Name: "f", Class: Compute, Handler: func(Call) (any, error) { return 1, nil }})
	s.SetSession(Session{ID: "s", Seq: 77})
	var seq any
	s.SetOnEvent(func(e Event) {
		if e.Kind == EventCall {
			seq = e.Payload["seq"]
		}
	})
	run(t, s, `f()`)
	if seq != int64(77) {
		t.Errorf("EventCall seq = %v (%T), want 77", seq, seq)
	}
}
