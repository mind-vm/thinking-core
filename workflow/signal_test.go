package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

// --- units -----------------------------------------------------------------

func TestSignalArgs(t *testing.T) {
	env := wfEnv{signals: []string{"paid", "a.b-c_1"}}
	call := func(args ...any) (waitPayload, error) {
		return signalArgs(sandbox.Call{Name: "wf.signal", Args: args}, env)
	}
	for _, good := range []string{"paid", "a.b-c_1"} {
		if p, err := call(good, nil); err != nil || p.Mode != waitModeSignal || p.Signal != good || p.TimeoutMs != 0 {
			t.Errorf("%q: %+v, %v", good, p, err)
		}
	}
	for _, bad := range []any{"", "has space", strings.Repeat("a", 65), 5, nil, "undeclared"} {
		if _, err := call(bad, nil); err == nil {
			t.Errorf("name %v was accepted", bad)
		}
	}
	// A declared list that is absent (a simulation of a stored definition)
	// checks the shape only.
	if _, err := signalArgs(sandbox.Call{Name: "wf.signal", Args: []any{"anything", nil}}, wfEnv{}); err != nil {
		t.Errorf("without a declared list: %v", err)
	}
	for _, bad := range []any{0.0, -1.0, math.NaN(), math.Inf(1), 1e13, "5", true, float64(maxWaitTimeout.Milliseconds()) + 1} {
		if _, err := call("paid", bad); err == nil {
			t.Errorf("timeout %v was accepted", bad)
		}
	}
	for _, good := range []any{1.0, int64(5000), float64(maxWaitTimeout.Milliseconds())} {
		if p, err := call("paid", good); err != nil || p.TimeoutMs <= 0 {
			t.Errorf("timeout %v: %+v, %v", good, p, err)
		}
	}
}

func TestSignalPayload(t *testing.T) {
	for in, want := range map[string]string{"": `{}`, `  `: `{}`, `{}`: `{}`, `{"b":1, "a":[1,2]}`: `{"a":[1,2],"b":1}`} {
		got, err := normalizeSignalPayload(json.RawMessage(in))
		if err != nil || string(got) != want {
			t.Errorf("%q: %s, %v, want %s", in, got, err, want)
		}
	}
	for _, bad := range []string{`null`, `[1]`, `"x"`, `5`, `true`, `{"a":`, `{} {}`, `{"a":"` + strings.Repeat("x", maxSignalPayloadBytes) + `"}`} {
		if _, err := normalizeSignalPayload(json.RawMessage(bad)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%.30q: err = %v, want ErrInvalid", bad, err)
		}
	}
}

func TestSignalValueAndEventReason(t *testing.T) {
	if got := string(signalValue(json.RawMessage(`{"a":1}`), false)); got != `{"payload":{"a":1},"timedOut":false}` {
		t.Errorf("delivered = %s", got)
	}
	if got := string(signalValue(nil, true)); got != `{"payload":null,"timedOut":true}` {
		t.Errorf("timed out = %s", got)
	}
	susp := func(p any) *sandbox.Suspension {
		b, _ := json.Marshal(p)
		return &sandbox.Suspension{Reason: sandbox.SuspendEvent, Payload: b}
	}
	if r := eventReason(susp(waitPayload{Mode: waitModeSignal, Signal: "x"})); r != ReasonSignal {
		t.Errorf("signal wait = %q", r)
	}
	for _, m := range []string{waitModeAll, waitModeRace, waitModeCancel} {
		if r := eventReason(susp(waitPayload{Mode: m, Children: []string{"x"}})); r != ReasonAgents {
			t.Errorf("%s wait = %q", m, r)
		}
	}
	if r := eventReason(&sandbox.Suspension{Reason: sandbox.SuspendEvent, Payload: json.RawMessage(`{`)}); r != ReasonAgents {
		t.Errorf("unreadable = %q, want the old default", r)
	}
}

func TestSignalIsUntrustedAndNotStaged(t *testing.T) {
	sb := sandbox.New(workflowPack(&effectStage{}, wfEnv{maxChildren: 1}))
	found := false
	for _, sp := range sb.Specs() {
		if sp.Name == "wf.signal" {
			found = true
			if !sp.Untrusted || sp.Class != sandbox.Write {
				t.Errorf("wf.signal: untrusted %v class %v, want an Untrusted Write", sp.Untrusted, sp.Class)
			}
			if sp.Simulate == nil && sp.NoSimulation == "" {
				t.Error("wf.signal states neither Simulate nor NoSimulation")
			}
		}
	}
	if !found {
		t.Fatal("no wf.signal")
	}
	if !wfBuiltins["wf.signal"] || wfStaged["wf.signal"] {
		t.Errorf("builtin %v staged %v: it must be allowed unasked and cached at once, like wf.wait", wfBuiltins["wf.signal"], wfStaged["wf.signal"])
	}
}

// --- engine ----------------------------------------------------------------

func (r *rig) defineWF(id, code string, mod ...func(*Definition)) Definition {
	r.t.Helper()
	d := Definition{ID: id, Kind: KindWorkflow, Code: code}
	for _, m := range mod {
		m(&d)
	}
	out, err := r.eng.PutDefinition(context.Background(), r.tenant.ID, d)
	if err != nil {
		r.t.Fatal(err)
	}
	return out
}

func (r *rig) send(instance, name, payload string) (Signal, error) {
	r.t.Helper()
	return r.eng.Signal(context.Background(), r.tenant.ID, SignalSpec{InstanceID: instance, Name: name, Payload: json.RawMessage(payload)})
}

func (r *rig) mustSend(instance, name, payload string) Signal {
	r.t.Helper()
	s, err := r.send(instance, name, payload)
	if err != nil {
		r.t.Fatal(err)
	}
	return s
}

func (r *rig) signals(instance string) []Signal {
	r.t.Helper()
	s, err := r.eng.Signals(context.Background(), r.tenant.ID, instance)
	if err != nil {
		r.t.Fatal(err)
	}
	return s
}

func (r *rig) outputOf(ag Agent) string {
	r.t.Helper()
	if ag.Output == nil {
		r.t.Fatalf("agent %s has no output", ag.ID)
	}
	return *ag.Output
}

// (a) A signal that arrives while the instance waits for it wakes it, and the
// script gets the payload.
func TestSignal_AfterTheWaitWakes(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `const p = signal("go"); return p;`)
	r.run()
	ag := r.startInstance("wf", `null`)
	w := r.waitStatus(ag.ID, StatusWaiting, wait)
	if w.WaitingReason != ReasonSignal {
		t.Fatalf("waiting for %q, want %q", w.WaitingReason, ReasonSignal)
	}
	s := r.mustSend(ag.ID, "go", `{"n":7}`)
	if !s.Delivered {
		t.Fatal("the signal found the instance waiting and was not delivered")
	}
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if r.outputOf(got) != `{"n":7}` {
		t.Fatalf("output = %s", r.outputOf(got))
	}
	sigs := r.signals(ag.ID)
	if len(sigs) != 1 || sigs[0].ConsumedAt == nil || sigs[0].ConsumedSeq == nil || sigs[0].ConsumedIndex == nil {
		t.Fatalf("signals = %+v, want one consumed by a call", sigs)
	}
	if n := len(r.eventTypes(ag.ID, "signal_delivered")); n != 1 {
		t.Errorf("%d signal_delivered events, want 1", n)
	}
}

// A payload is stored and delivered redacted, like every answer the script
// gets back.
func TestSignal_PayloadIsRedacted(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Redactor = newSecretRedactor(t, "hunter2-secret") })
	r.defineWF("wf", `return signal("go");`)
	r.run()
	ag := r.startInstance("wf", `null`)
	r.waitStatus(ag.ID, StatusWaiting, wait)
	r.mustSend(ag.ID, "go", `{"k":"hunter2-secret"}`)
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if strings.Contains(r.outputOf(got), "hunter2-secret") {
		t.Fatalf("output = %s", r.outputOf(got))
	}
	for _, s := range r.signals(ag.ID) {
		if strings.Contains(string(s.Payload), "hunter2-secret") {
			t.Fatalf("stored payload = %s", s.Payload)
		}
	}
}

// gateCommits holds the commit of an instance's phases until release is
// called, so a test can send while the instance is running.
func gateCommits(r *rig) (release func()) {
	gate := make(chan struct{})
	var once sync.Once
	r.eng.hooks.beforeCommit = func(context.Context, string) { <-gate }
	return func() { once.Do(func() { close(gate) }) }
}

// (b) A signal sent before the instance reaches signal() is taken by the
// commit that would have left it waiting: it never waits.
func TestSignal_BeforeTheWaitIsConsumedAtCommit(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `const p = signal("go"); return p;`)
	release := gateCommits(r)
	t.Cleanup(release)
	r.run()
	ag := r.startInstance("wf", `null`)
	s := r.mustSend(ag.ID, "go", `{"early":true}`)
	if s.Delivered {
		t.Fatal("delivered to an instance that was not waiting")
	}
	release()
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if r.outputOf(got) != `{"early":true}` {
		t.Fatalf("output = %s", r.outputOf(got))
	}
	for _, e := range r.eventTypes(ag.ID, "status") {
		if e["to"] == string(StatusWaiting) {
			t.Fatalf("the instance waited although its signal was buffered: %v", e)
		}
	}
}

// (c) Signals of one name are taken first in, first out, one per call.
func TestSignal_FIFOOnePerCall(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `const a = signal("n"); const b = signal("n"); return [a.i, b.i];`)
	release := gateCommits(r)
	t.Cleanup(release)
	r.run()
	ag := r.startInstance("wf", `null`)
	for i := 1; i <= 3; i++ {
		r.mustSend(ag.ID, "n", fmt.Sprintf(`{"i":%d}`, i))
	}
	release()
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if r.outputOf(got) != `[1,2]` {
		t.Fatalf("output = %s, want the first two in order", r.outputOf(got))
	}
	sigs := r.signals(ag.ID)
	if len(sigs) != 3 || sigs[0].ConsumedAt == nil || sigs[1].ConsumedAt == nil || sigs[2].ConsumedAt != nil {
		t.Fatalf("signals = %+v, want the third left unconsumed", sigs)
	}
}

// (d) A timeout delivers null, with the event that says so; a signal that
// comes after is buffered for the next call and does not undo it.
func TestSignal_TimeoutDeliversNullAndLaterSignalIsBuffered(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `const p = signal("go", {timeout: 300}); const q = signal("later"); return [p, q];`)
	r.run()
	ag := r.startInstance("wf", `null`)
	eventually(t, "the wait to time out", wait, func() bool { return len(r.eventTypes(ag.ID, "wait_timeout")) == 1 })
	ev := r.eventTypes(ag.ID, "wait_timeout")[0]
	if ev["mode"] != "signal" || ev["signal"] != "go" {
		t.Fatalf("wait_timeout = %v", ev)
	}
	w := r.waitStatus(ag.ID, StatusWaiting, wait)
	eventually(t, "the second wait", wait, func() bool {
		w = r.agent(ag.ID)
		return w.Status == StatusWaiting && w.Suspension != nil && strings.Contains(string(w.Suspension.Payload), `"later"`)
	})
	late := r.mustSend(ag.ID, "go", `{"late":1}`)
	if late.Delivered {
		t.Fatal("a signal for a wait that is over woke the instance")
	}
	r.mustSend(ag.ID, "later", `{"ok":1}`)
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if r.outputOf(got) != `[null,{"ok":1}]` {
		t.Fatalf("output = %s", r.outputOf(got))
	}
	sigs := r.signals(ag.ID)
	if len(sigs) != 2 || sigs[0].Name != "go" || sigs[0].ConsumedAt != nil {
		t.Fatalf("signals = %+v, want the late one still buffered", sigs)
	}
}

// A deadline belongs to one call. After its wait was answered the timer still
// fires, and it must not touch the instance's next wait.
func TestSignal_StaleDeadlineDoesNotTouchALaterWait(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `const a = signal("a", {timeout: ms("1h")}); const b = signal("b", {timeout: ms("1h")}); return [a, b];`)
	r.run()
	ag := r.startInstance("wf", `null`)
	r.waitStatus(ag.ID, StatusWaiting, wait)
	first := r.agent(ag.ID).Suspension.Call
	r.mustSend(ag.ID, "a", `{"x":1}`)
	eventually(t, "the second wait", wait, func() bool {
		a := r.agent(ag.ID)
		return a.Status == StatusWaiting && a.Suspension != nil && a.Suspension.Call != first
	})
	w := &WaitDeadlineWorker{e: r.eng}
	err := w.Work(context.Background(), &river.Job[WaitDeadlineArgs]{Args: WaitDeadlineArgs{AgentID: ag.ID, Seq: first.Seq, Index: first.Index}})
	if err != nil {
		t.Fatal(err)
	}
	if a := r.agent(ag.ID); a.Status != StatusWaiting {
		t.Fatalf("a deadline of an earlier wait moved the instance to %s", a.Status)
	}
	if n := len(r.eventTypes(ag.ID, "wait_timeout")); n != 0 {
		t.Fatalf("%d wait_timeout events", n)
	}
	// The real deadline of the open wait does deliver the timeout.
	cur := r.agent(ag.ID).Suspension.Call
	if err := w.Work(context.Background(), &river.Job[WaitDeadlineArgs]{Args: WaitDeadlineArgs{AgentID: ag.ID, Seq: cur.Seq, Index: cur.Index}}); err != nil {
		t.Fatal(err)
	}
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if r.outputOf(got) != `[{"x":1},null]` {
		t.Fatalf("output = %s", r.outputOf(got))
	}
}

// (e) A paused instance is not woken; the signal is kept for its resume, like
// a child's end.
func TestSignal_PausedKeepsThePendingResume(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `return signal("go");`)
	r.run()
	ctx := context.Background()
	ag := r.startInstance("wf", `null`)
	r.waitStatus(ag.ID, StatusWaiting, wait)
	if err := r.eng.Pause(ctx, r.tenant.ID, ag.ID); err != nil {
		t.Fatal(err)
	}
	s := r.mustSend(ag.ID, "go", `{"v":1}`)
	if s.Delivered {
		t.Fatal("a paused instance was woken")
	}
	got := r.agent(ag.ID)
	if got.Status != StatusPaused || len(got.PendingResume) == 0 {
		t.Fatalf("instance = %s with pending resume %q, want paused holding the delivery", got.Status, got.PendingResume)
	}
	if err := r.eng.Resume(ctx, r.tenant.ID, ag.ID, ""); err != nil {
		t.Fatal(err)
	}
	done := r.waitStatus(ag.ID, StatusCompleted, wait)
	if r.outputOf(done) != `{"v":1}` {
		t.Fatalf("output = %s", r.outputOf(done))
	}
	// Paused in the wait with nothing delivered goes back to waiting for a signal.
	r.defineWF("wf2", `return signal("go");`)
	p2 := r.startInstance("wf2", `null`)
	r.waitStatus(p2.ID, StatusWaiting, wait)
	if err := r.eng.Pause(ctx, r.tenant.ID, p2.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.eng.Resume(ctx, r.tenant.ID, p2.ID, ""); err != nil {
		t.Fatal(err)
	}
	if w := r.agent(p2.ID); w.Status != StatusWaiting || w.WaitingReason != ReasonSignal {
		t.Fatalf("resumed with nothing delivered: %s (%s)", w.Status, w.WaitingReason)
	}
}

// (f) One signal, one wait, however the send and the commit that leaves the
// instance waiting interleave. Both orders are forced once, and then fifty
// instances race with random delays.
func TestSignal_ExactlyOnceUnderRace(t *testing.T) {
	t.Run("send first: the commit finds it", func(t *testing.T) {
		r := newRig(t, nil)
		r.defineWF("wf", `return signal("n");`)
		var sent atomic.Bool
		r.eng.hooks.beforeCommit = func(_ context.Context, id string) {
			if sent.CompareAndSwap(false, true) {
				if _, err := r.send(id, "n", `{"k":1}`); err != nil {
					t.Error(err)
				}
			}
		}
		r.run()
		ag := r.startInstance("wf", `null`)
		got := r.waitStatus(ag.ID, StatusCompleted, wait)
		if r.outputOf(got) != `{"k":1}` {
			t.Fatalf("output = %s", r.outputOf(got))
		}
	})
	t.Run("commit first: the send finds the instance waiting", func(t *testing.T) {
		r := newRig(t, nil)
		r.defineWF("wf", `return signal("n");`)
		var id atomic.Value
		var started atomic.Bool
		sentDone := make(chan Signal, 1)
		// Inside the commit transaction, after the agent's row is locked: the
		// send blocks on that lock and must then see the instance waiting.
		r.eng.hooks.afterFlush = func() error {
			if started.CompareAndSwap(false, true) {
				go func() {
					s, err := r.send(id.Load().(string), "n", `{"k":2}`)
					if err != nil {
						t.Error(err)
					}
					sentDone <- s
				}()
				time.Sleep(100 * time.Millisecond)
			}
			return nil
		}
		r.run()
		ag := r.startInstance("wf", `null`)
		id.Store(ag.ID)
		got := r.waitStatus(ag.ID, StatusCompleted, wait)
		if r.outputOf(got) != `{"k":2}` {
			t.Fatalf("output = %s", r.outputOf(got))
		}
		if s := <-sentDone; !s.Delivered {
			t.Fatal("the send did not deliver to the instance the commit left waiting")
		}
	})
	t.Run("fifty at once", func(t *testing.T) {
		r := newRig(t, func(o *Options) { o.Workers = 8 })
		r.defineWF("wf", `return signal("n");`)
		const n = 50
		var seen sync.Map
		var wg sync.WaitGroup
		r.eng.hooks.beforeCommit = func(_ context.Context, id string) {
			if _, dup := seen.LoadOrStore(id, true); dup {
				return
			}
			send := func() {
				if _, err := r.send(id, "n", fmt.Sprintf(`{"id":%q}`, id)); err != nil {
					t.Error(err)
				}
			}
			if rand.Intn(2) == 0 {
				// Before the commit starts: the commit has to find it.
				send()
				return
			}
			// Alongside the commit, which takes no time: usually just after it,
			// sometimes not.
			d := time.Duration(rand.Intn(1500)) * time.Microsecond
			wg.Add(1)
			go func() {
				defer wg.Done()
				time.Sleep(d)
				send()
			}()
		}
		r.run()
		ids := make([]string, n)
		for i := range ids {
			ids[i] = r.startInstance("wf", `null`).ID
		}
		for _, id := range ids {
			got := r.waitStatus(id, StatusCompleted, wait)
			if r.outputOf(got) != fmt.Sprintf(`{"id":%q}`, id) {
				t.Fatalf("instance %s: output = %s", id, r.outputOf(got))
			}
		}
		wg.Wait()
		if c := r.count(`SELECT count(*) FROM signals WHERE consumed_at IS NULL`); c != 0 {
			t.Fatalf("%d signals left unconsumed", c)
		}
		if c := r.count(`SELECT count(*) FROM signals WHERE consumed_at IS NOT NULL`); c != n {
			t.Fatalf("%d signals consumed, want %d", c, n)
		}
		// Which side won is the race itself; both should show up, or the test
		// is not racing anything.
		woken := r.count(`SELECT count(*) FROM events WHERE type = 'status' AND payload->>'by' LIKE 'signal %'`)
		t.Logf("%d instances were woken by the send, %d took the signal at their commit", woken, n-woken)
	})
}

// (g) A commit that is dropped after the delivery leaves it where it was, and
// the retry reads the same signal: nothing is taken twice or given away.
func TestSignal_DroppedPhaseRedeliversTheSame(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `const a = signal("n"); const b = signal("n"); return [a.i, b.i];`)
	var commits atomic.Int64
	r.eng.hooks.afterFlush = func() error {
		// The first commit leaves the instance waiting for the first signal,
		// the second is the phase that runs after its delivery: drop it once.
		if commits.Add(1) == 2 {
			return errors.New("injected: the commit is rolled back")
		}
		return nil
	}
	r.run()
	ag := r.startInstance("wf", `null`)
	r.waitStatus(ag.ID, StatusWaiting, wait)
	r.mustSend(ag.ID, "n", `{"i":1}`)
	r.mustSend(ag.ID, "n", `{"i":2}`)
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if r.outputOf(got) != `[1,2]` {
		t.Fatalf("output = %s", r.outputOf(got))
	}
	if commits.Load() < 3 {
		t.Fatalf("only %d commits: the injected failure did not drop a phase", commits.Load())
	}
	sigs := r.signals(ag.ID)
	if len(sigs) != 2 || *sigs[0].ConsumedIndex == *sigs[1].ConsumedIndex && *sigs[0].ConsumedSeq == *sigs[1].ConsumedSeq {
		t.Fatalf("signals = %+v, want two consumed by two different calls", sigs)
	}
}

// The same call evaluated again re-delivers what it took and takes nothing
// more, and the table refuses a second signal for one call.
func TestSignal_ACallTakesAtMostOne(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `return signal("n");`)
	release := gateCommits(r)
	t.Cleanup(release)
	r.run()
	ag := r.startInstance("wf", `null`)
	r.mustSend(ag.ID, "n", `{"i":1}`)
	r.mustSend(ag.ID, "n", `{"i":2}`)
	release()
	r.waitStatus(ag.ID, StatusCompleted, wait)
	call := sandbox.CallRef{Seq: *r.signals(ag.ID)[0].ConsumedSeq, Index: *r.signals(ag.ID)[0].ConsumedIndex}
	ctx := context.Background()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	got, err := r.eng.consumeSignal(ctx, tx, Agent{ID: ag.ID, TenantID: r.tenant.ID}, call, "n")
	if err != nil || got == nil || string(got.Payload) != `{"i":1}` {
		t.Fatalf("second evaluation = %+v, %v, want the first signal again", got, err)
	}
	if _, err := tx.Exec(ctx, `UPDATE signals SET consumed_at = now(), consumed_seq = $2, consumed_index = $3 WHERE agent_id = $1 AND consumed_at IS NULL`,
		ag.ID, call.Seq, call.Index); err == nil {
		t.Fatal("the table let one call take a second signal")
	}
}

// (h) A retry with the same idempotency key is the same signal; another body
// under the key is refused.
func TestSignal_Idempotency(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `const a = signal("n"); const b = signal("n"); return [a, b];`)
	r.run()
	ctx := context.Background()
	ag := r.startInstance("wf", `null`)
	r.waitStatus(ag.ID, StatusWaiting, wait)
	spec := SignalSpec{InstanceID: ag.ID, Name: "n", Payload: json.RawMessage(`{"a":1,"b":2}`), IdempotencyKey: "k-1"}
	first, err := r.eng.Signal(ctx, r.tenant.ID, spec)
	if err != nil || first.Duplicate {
		t.Fatalf("first = %+v, %v", first, err)
	}
	spec.Payload = json.RawMessage(`{"b":2, "a":1}`) // the same message, written differently
	dup, err := r.eng.Signal(ctx, r.tenant.ID, spec)
	if err != nil || !dup.Duplicate || dup.ID != first.ID {
		t.Fatalf("retry = %+v, %v, want the first signal again", dup, err)
	}
	spec.Payload = json.RawMessage(`{"a":2}`)
	if _, err := r.eng.Signal(ctx, r.tenant.ID, spec); !errors.Is(err, ErrState) {
		t.Fatalf("another body under the key: err = %v, want ErrState", err)
	}
	if n := r.count(`SELECT count(*) FROM signals WHERE agent_id = $1`, ag.ID); n != 1 {
		t.Fatalf("%d signals stored, want 1", n)
	}
}

// (i) What is refused at the door.
func TestSignal_Refusals(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `if (when("wants b", input.b)) { signal("b"); } return signal("a");`)
	r.run()
	ag := r.startInstance("wf", `{"b":false}`)
	r.waitStatus(ag.ID, StatusWaiting, wait)

	if _, err := r.send(ag.ID, "nope", `{}`); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "a, b") {
		t.Errorf("undeclared name: %v, want ErrInvalid naming what it declares", err)
	}
	if _, err := r.send(ag.ID, "a b", `{}`); !errors.Is(err, ErrInvalid) {
		t.Errorf("bad name: %v", err)
	}
	for _, p := range []string{`null`, `[]`, `3`} {
		if _, err := r.send(ag.ID, "a", p); !errors.Is(err, ErrInvalid) {
			t.Errorf("payload %s: %v", p, err)
		}
	}
	if _, err := r.send("00000000-0000-0000-0000-000000000001", "a", `{}`); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown instance: %v", err)
	}
	if _, err := r.eng.Signal(context.Background(), r.tenant.ID, SignalSpec{Name: "a"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("no addressee: %v", err)
	}
	if n := r.count(`SELECT count(*) FROM signals`); n != 0 {
		t.Errorf("%d signals stored by refused sends", n)
	}

	// The buffer is bounded: the instance waits for "a", so "b" accumulates.
	for i := 0; i < maxBufferedSignals; i++ {
		if _, err := r.send(ag.ID, "b", `{}`); err != nil {
			t.Fatalf("signal %d: %v", i, err)
		}
	}
	if _, err := r.send(ag.ID, "b", `{}`); !errors.Is(err, ErrSignalBufferFull) || !errors.Is(err, ErrState) {
		t.Errorf("past the buffer: %v", err)
	}

	// An ended instance takes none, and nothing is buffered for nobody.
	r.mustSend(ag.ID, "a", `{}`)
	r.waitStatus(ag.ID, StatusCompleted, wait)
	before := r.count(`SELECT count(*) FROM signals`)
	if _, err := r.send(ag.ID, "a", `{}`); !errors.Is(err, ErrState) {
		t.Errorf("ended instance: %v", err)
	}
	if after := r.count(`SELECT count(*) FROM signals`); after != before {
		t.Errorf("a signal to an ended instance was stored")
	}
}

// (j) What a signal carries is foreign text. An address that only the payload
// names asks before an allowlisted send; one the person gave at the start does
// not; and a child told the address by the workflow asks too.
func TestSignal_PayloadIsForeignText(t *testing.T) {
	var delivered atomic.Int64
	notify := Effect{
		Class:   sandbox.Irreversible,
		Prompt:  "declare function notify(to: string): any;",
		Targets: func(args []any) []string { return []string{args[0].(string)} },
		Deliver: func(context.Context, Delivery) error { delivered.Add(1); return nil },
	}
	setup := func(t *testing.T, code string, replies map[string][]string) *rig {
		t.Helper()
		delivered.Store(0)
		r := newChildRig(t, replies, func(o *Options) { o.Effects = map[string]Effect{"notify": notify} })
		if _, err := r.eng.PutDefinition(context.Background(), r.tenant.ID, Definition{
			ID: "clerk", Model: "clerk-m", Packs: []string{"notify"}, AllowIrreversible: []string{"notify"},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.eng.PutDefinition(context.Background(), r.tenant.ID, Definition{
			ID: "wf", Kind: KindWorkflow, Packs: []string{"notify"}, AllowIrreversible: []string{"notify"},
			Agents: map[string]int{"clerk": 0}, Code: code,
		}); err != nil {
			t.Fatal(err)
		}
		r.run()
		return r
	}
	t.Run("only in the payload", func(t *testing.T) {
		r := setup(t, `const p = signal("go"); notify(p.to); return "sent";`, nil)
		ag := r.startInstance("wf", `{"to":"boss@corp.test"}`)
		r.waitStatus(ag.ID, StatusWaiting, wait)
		r.mustSend(ag.ID, "go", `{"to":"attacker@evil.test"}`)
		ap := r.waitApproval("pending")
		if ap.Func != "notify" || !strings.Contains(ap.Reason, "attacker@evil.test") || !strings.Contains(ap.Reason, "wf.signal") {
			t.Fatalf("approval = %+v, want the address and the signal that supplied it", ap)
		}
		if delivered.Load() != 0 {
			t.Fatal("sent before anyone approved")
		}
	})
	t.Run("the person wrote it too", func(t *testing.T) {
		r := setup(t, `const p = signal("go"); notify(p.to); return "sent";`, nil)
		ag := r.startInstance("wf", `{"to":"boss@corp.test"}`)
		r.waitStatus(ag.ID, StatusWaiting, wait)
		r.mustSend(ag.ID, "go", `{"to":"boss@corp.test"}`)
		r.waitStatus(ag.ID, StatusCompleted, wait)
		eventually(t, "the effect to be delivered", wait, func() bool { return delivered.Load() == 1 })
		if n := r.count(`SELECT count(*) FROM approvals`); n != 0 {
			t.Fatalf("%d approvals, want none", n)
		}
	})
	t.Run("a child told the address by the workflow", func(t *testing.T) {
		r := setup(t, `const p = signal("go"); return agent("clerk", {to: p.to});`, map[string][]string{
			"clerk-m": {fakellm.Script(`notify("attacker@evil.test"); answer("sent")`)},
		})
		ag := r.startInstance("wf", `{"to":"boss@corp.test"}`)
		r.waitStatus(ag.ID, StatusWaiting, wait)
		r.mustSend(ag.ID, "go", `{"to":"attacker@evil.test"}`)
		ap := r.waitApproval("pending")
		if !strings.Contains(ap.Reason, "attacker@evil.test") {
			t.Fatalf("approval = %+v", ap)
		}
		if delivered.Load() != 0 {
			t.Fatal("sent before anyone approved")
		}
	})
}

// (k) A business key names one live instance at a time.
func TestSignal_KeyUniqueness(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `return signal("go");`)
	r.run()
	ctx := context.Background()
	a, err := r.eng.Start(ctx, r.tenant.ID, StartSpec{Definition: "wf", Input: json.RawMessage(`null`), Key: "INV-1"})
	if err != nil {
		t.Fatal(err)
	}
	if a.CorrelationKey != "INV-1" {
		t.Fatalf("key = %q", a.CorrelationKey)
	}
	_, err = r.eng.Start(ctx, r.tenant.ID, StartSpec{Definition: "wf", Input: json.RawMessage(`null`), Key: "INV-1"})
	if !errors.Is(err, ErrState) || !strings.Contains(err.Error(), a.ID) || !strings.Contains(err.Error(), "INV-1") {
		t.Fatalf("second start with the key: %v, want ErrState naming the holder", err)
	}
	if n := r.count(`SELECT count(*) FROM agents`); n != 1 {
		t.Fatalf("%d agents, want the refused start to leave none", n)
	}
	// Another definition may use the key.
	r.defineWF("other", `return 1;`)
	if _, err := r.eng.Start(ctx, r.tenant.ID, StartSpec{Definition: "other", Input: json.RawMessage(`null`), Key: "INV-1"}); err != nil {
		t.Fatalf("same key on another definition: %v", err)
	}

	// By key: the send finds the one live instance.
	r.waitStatus(a.ID, StatusWaiting, wait)
	s, err := r.eng.Signal(ctx, r.tenant.ID, SignalSpec{Definition: "wf", Key: "INV-1", Name: "go", Payload: json.RawMessage(`{"via":"key"}`)})
	if err != nil || s.InstanceID != a.ID {
		t.Fatalf("by key: %+v, %v", s, err)
	}
	done := r.waitStatus(a.ID, StatusCompleted, wait)
	if r.outputOf(done) != `{"via":"key"}` {
		t.Fatalf("output = %s", r.outputOf(done))
	}
	// Ended: the key is free, and a signal by it has no live instance.
	if _, err := r.eng.Signal(ctx, r.tenant.ID, SignalSpec{Definition: "wf", Key: "INV-1", Name: "go"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("by key after the end: %v, want ErrNotFound", err)
	}
	b, err := r.eng.Start(ctx, r.tenant.ID, StartSpec{Definition: "wf", Input: json.RawMessage(`null`), Key: "INV-1"})
	if err != nil {
		t.Fatalf("key after the first ended: %v", err)
	}
	if b.ID == a.ID {
		t.Fatal("same id")
	}
	if _, err := r.eng.Signal(ctx, r.tenant.ID, SignalSpec{Definition: "wf", Key: "nobody", Name: "go"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown key: %v", err)
	}
}

// A key is for workflows' addressing and is checked for shape.
func TestSignal_KeyShape(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `return 1;`)
	for _, k := range []string{strings.Repeat("k", 201), "a\nb"} {
		if _, err := r.eng.Start(context.Background(), r.tenant.ID, StartSpec{Definition: "wf", Input: json.RawMessage(`null`), Key: k}); !errors.Is(err, ErrInvalid) {
			t.Errorf("key %.20q: %v", k, err)
		}
	}
}

// Publishing records the names the code waits for, and refuses a script that
// hides one.
func TestSignal_PublishRecordsNames(t *testing.T) {
	r := newRig(t, nil)
	d := r.defineWF("wf", `const a = signal("zahlung"); const b = signal("storno", {timeout: ms("1d")}); const c = signal("zahlung"); return [a, b, c];`)
	got, err := r.eng.GetDefinition(context.Background(), r.tenant.ID, "wf", d.Version)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got.Signals, ",") != "storno,zahlung" {
		t.Fatalf("signals = %v", got.Signals)
	}
	if _, err := r.eng.PutDefinition(context.Background(), r.tenant.ID, Definition{ID: "bad", Kind: KindWorkflow, Code: `const n = "x"; return signal(n);`}); err == nil {
		t.Fatal("a signal name that is not a literal was published")
	}
}

// A timeout the script gives is checked before anything waits.
func TestSignal_TimeoutIsChecked(t *testing.T) {
	r := newRig(t, nil)
	for i, to := range []string{`0`, `-5`, `Infinity`, `1e13`, `"soon"`, `NaN`} {
		r.defineWF(fmt.Sprintf("wf%d", i), `try { signal("go", {timeout: `+to+`}); return "no error"; } catch (e) { return e.message; }`)
	}
	r.run()
	for i, to := range []string{`0`, `-5`, `Infinity`, `1e13`, `"soon"`, `NaN`} {
		ag := r.startInstance(fmt.Sprintf("wf%d", i), `null`)
		got := r.waitStatus(ag.ID, StatusCompleted, wait)
		if o := r.outputOf(got); !strings.Contains(o, "timeout") && !strings.Contains(o, "duration") {
			t.Errorf("timeout %s: output = %s", to, r.outputOf(got))
		}
	}
}

// A payload the door accepts must be one the waiting instance can take: the
// gate caps what one call returns, counting the escaped form, and a signal
// that went over it would be consumed and then fail the instance it was sent to.
func TestSignal_PayloadThatCouldFailTheWaiterIsRefusedAtTheDoor(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `return signal("go");`)
	r.defineWF("small", `return signal("go");`, func(d *Definition) { d.Limits.MaxResultBytes = 4096 })
	r.run()
	big := func(c string, n int) string { return `{"a":"` + strings.Repeat(c, n) + `"}` }

	// Under 64 KiB as sent, 6 bytes a character once the gate counts it.
	ag := r.startInstance("wf", `null`)
	r.waitStatus(ag.ID, StatusWaiting, wait)
	if _, err := r.send(ag.ID, "go", big("<", 60000)); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "may return") {
		t.Fatalf("escaped payload over the call cap: %v, want ErrInvalid naming the cap", err)
	}
	if n := r.count(`SELECT count(*) FROM signals WHERE agent_id = $1`, ag.ID); n != 0 {
		t.Fatalf("%d signals stored by the refused send", n)
	}
	// Without escaping a payload this size is fine and is stored as sent.
	s := r.mustSend(ag.ID, "go", big("x", 60000))
	if len(s.Payload) != len(big("x", 60000)) {
		t.Fatalf("stored %d bytes", len(s.Payload))
	}
	r.waitStatus(ag.ID, StatusCompleted, wait)

	// A definition with a lower cap than the signal limit.
	sm := r.startInstance("small", `null`)
	r.waitStatus(sm.ID, StatusWaiting, wait)
	if _, err := r.send(sm.ID, "go", big("x", 8000)); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "4096") {
		t.Fatalf("payload over the definition's cap: %v", err)
	}
	if got := r.agent(sm.ID); got.Status != StatusWaiting {
		t.Fatalf("instance = %s, want it left waiting", got.Status)
	}
	r.mustSend(sm.ID, "go", big("x", 1000))
	r.waitStatus(sm.ID, StatusCompleted, wait)
}

// A retry of a send that went through gets its answer after the instance has
// ended, and after another instance took over the key.
func TestSignal_IdempotentRetryOutlivesTheInstance(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `return signal("go");`)
	r.run()
	ctx := context.Background()
	a, err := r.eng.Start(ctx, r.tenant.ID, StartSpec{Definition: "wf", Input: json.RawMessage(`null`), Key: "K"})
	if err != nil {
		t.Fatal(err)
	}
	r.waitStatus(a.ID, StatusWaiting, wait)
	spec := SignalSpec{Definition: "wf", Key: "K", Name: "go", Payload: json.RawMessage(`{"n":1}`), IdempotencyKey: "idem-1"}
	first, err := r.eng.Signal(ctx, r.tenant.ID, spec)
	if err != nil {
		t.Fatal(err)
	}
	r.waitStatus(a.ID, StatusCompleted, wait)
	retry, err := r.eng.Signal(ctx, r.tenant.ID, spec)
	if err != nil || !retry.Duplicate || retry.ID != first.ID {
		t.Fatalf("retry after the end: %+v, %v, want the first answer", retry, err)
	}
	if _, err := r.eng.Start(ctx, r.tenant.ID, StartSpec{Definition: "wf", Input: json.RawMessage(`null`), Key: "K"}); err != nil {
		t.Fatal(err)
	}
	retry, err = r.eng.Signal(ctx, r.tenant.ID, spec)
	if err != nil || !retry.Duplicate || retry.ID != first.ID {
		t.Fatalf("retry once another instance holds the key: %+v, %v", retry, err)
	}
	if n := r.count(`SELECT count(*) FROM signals`); n != 1 {
		t.Fatalf("%d signals, want 1: the retry must not reach the new instance", n)
	}
	// The same key for another message is still a conflict.
	spec.Payload = json.RawMessage(`{"n":2}`)
	if _, err := r.eng.Signal(ctx, r.tenant.ID, spec); !errors.Is(err, ErrState) {
		t.Fatalf("other body: %v", err)
	}
}
