package workflow

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// --- units -----------------------------------------------------------------

func TestCorrelateSpecIsGatedStagedAndSimulated(t *testing.T) {
	sb := sandbox.New(workflowPack(&effectStage{}, wfEnv{maxChildren: 1}))
	found := false
	for _, sp := range sb.Specs() {
		if sp.Name == "wf.correlate" {
			found = true
			if sp.Class != sandbox.Write || sp.Untrusted {
				t.Errorf("wf.correlate: class %v untrusted %v, want a trusted Write", sp.Class, sp.Untrusted)
			}
			if sp.Simulate == nil && sp.NoSimulation == "" {
				t.Error("wf.correlate states neither Simulate nor NoSimulation")
			}
		}
	}
	if !found {
		t.Fatal("no wf.correlate")
	}
	if !wfBuiltins["wf.correlate"] || !wfStaged["wf.correlate"] {
		t.Errorf("builtin %v staged %v: it is the instance's own bookkeeping, and its record waits for the commit like stage's", wfBuiltins["wf.correlate"], wfStaged["wf.correlate"])
	}
}

func TestCorrelateKeyShape(t *testing.T) {
	for _, tc := range []struct {
		arg any
		ok  bool
	}{
		{"INV-1", true}, {"", false}, {strings.Repeat("k", 200), true}, {strings.Repeat("k", 201), false},
		{"a\nb", false}, {float64(7), false}, {nil, false},
	} {
		_, err := correlateKey(sandbox.Call{Name: "wf.correlate", Args: []any{tc.arg}})
		if (err == nil) != tc.ok {
			t.Errorf("key %.20v: err %v, want ok %v", tc.arg, err, tc.ok)
		}
	}
}

// --- engine ----------------------------------------------------------------

const correlateCatch = `try { correlate(input.k); return "ok"; } catch (e) { return "refused: " + e.message; }`

// The key is on the row once the phase committed, and a signal addressed by
// definition and key reaches the instance that set it.
func TestCorrelate_SetsTheKeyAndASignalByKeyReachesIt(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `correlate(input.k); const p = signal("go"); return p;`)
	r.run()
	ag := r.startInstance("wf", `{"k":"INV-9"}`)
	w := r.waitStatus(ag.ID, StatusWaiting, wait)
	if w.CorrelationKey != "INV-9" {
		t.Fatalf("key = %q, want INV-9", w.CorrelationKey)
	}
	s, err := r.eng.Signal(context.Background(), r.tenant.ID, SignalSpec{Definition: "wf", Key: "INV-9", Name: "go", Payload: json.RawMessage(`{"via":"key"}`)})
	if err != nil || s.InstanceID != ag.ID || !s.Delivered {
		t.Fatalf("signal by key: %+v, %v", s, err)
	}
	if got := r.waitStatus(ag.ID, StatusCompleted, wait); r.outputOf(got) != `{"via":"key"}` {
		t.Fatalf("output = %s", r.outputOf(got))
	}
}

// A second live instance asking for a key that is held gets an error it can
// catch, and the holder keeps the key.
func TestCorrelate_SecondLiveHolderIsRefusedCatchably(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `try { correlate(input.k); } catch (e) { return "refused: " + e.message; } return signal("go");`)
	r.run()
	first := r.startInstance("wf", `{"k":"INV-1"}`)
	r.waitStatus(first.ID, StatusWaiting, wait)
	second := r.startInstance("wf", `{"k":"INV-1","wait":true}`)
	got := r.waitStatus(second.ID, StatusCompleted, wait)
	out := r.outputOf(got)
	if !strings.Contains(out, "refused: ") || !strings.Contains(out, first.ID) || !strings.Contains(out, "INV-1") {
		t.Fatalf("output = %s, want a catchable refusal naming the holder and the key", out)
	}
	if got.CorrelationKey != "" {
		t.Fatalf("the refused instance has key %q", got.CorrelationKey)
	}
	if k := r.agent(first.ID).CorrelationKey; k != "INV-1" {
		t.Fatalf("holder key = %q", k)
	}
	// Another definition is another namespace.
	r.defineWF("other", correlateCatch)
	o := r.startInstance("other", `{"k":"INV-1"}`)
	if got := r.waitStatus(o.ID, StatusCompleted, wait); r.outputOf(got) != `"ok"` {
		t.Fatalf("same key on another definition: %s", r.outputOf(got))
	}
}

// Two instances that both passed Validate (nobody held the key yet) race to
// the commit: the unique index fails the loser's phase, and its retry is
// refused by Validate, which the script catches.
func TestCorrelate_ConflictAtCommitFailsThePhaseAndTheRetryIsRefused(t *testing.T) {
	r := newRig(t, nil)
	// The holder must stay live, or the key is free again by the time the
	// loser commits.
	r.defineWF("wf", `try { correlate(input.k); } catch (e) { return "refused: " + e.message; } signal("go"); return "ok";`)
	release := gateCommits(r)
	t.Cleanup(release)
	r.run()
	a := r.startInstance("wf", `{"k":"RACE"}`)
	b := r.startInstance("wf", `{"k":"RACE"}`)
	// Both phases have run their script (and so passed Validate) once their
	// commits are held; neither has written the key.
	eventually(t, "both phases to reach the commit", wait, func() bool { return r.count(`SELECT count(*) FROM agents WHERE correlation_key IS NOT NULL`) == 0 })
	release()
	eventually(t, "one to wait and one to be refused", wait, func() bool {
		return r.count(`SELECT count(*) FROM agents WHERE status = 'waiting'`) == 1 && r.count(`SELECT count(*) FROM agents WHERE status = 'completed'`) == 1
	})
	var outs []string
	for _, id := range []string{a.ID, b.ID} {
		if ag := r.agent(id); ag.Output != nil {
			outs = append(outs, *ag.Output)
		} else {
			outs = append(outs, `"ok"`)
		}
	}
	var ok, refused int
	for _, o := range outs {
		switch {
		case o == `"ok"`:
			ok++
		case strings.Contains(o, "already has the key"):
			refused++
		}
	}
	if ok != 1 || refused != 1 {
		t.Fatalf("outputs = %v, want one ok and one refusal", outs)
	}
	if n := r.count(`SELECT count(*) FROM agents WHERE correlation_key = 'RACE'`); n != 1 {
		t.Fatalf("%d instances hold the key", n)
	}
}

// The same key again is a no-op (a run after a wait asks again), a different
// one is refused once a key is set, and so is a key that came from the start.
func TestCorrelate_SameKeyIsIdempotentAndADifferentOneIsRefused(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `
correlate("A"); correlate("A");
let again = "none";
try { correlate("B"); } catch (e) { again = e.message; }
const p = signal("go");
correlate("A");
try { correlate("C"); } catch (e) { again += " | " + e.message; }
return again;`)
	r.run()
	ag := r.startInstance("wf", `null`)
	w := r.waitStatus(ag.ID, StatusWaiting, wait)
	if w.CorrelationKey != "A" {
		t.Fatalf("key = %q", w.CorrelationKey)
	}
	r.mustSend(ag.ID, "go", `{}`)
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	out := r.outputOf(got)
	if !strings.Contains(out, `already asked for the key`) && !strings.Contains(out, `already has the key`) {
		t.Fatalf("output = %s, want the refusal of B", out)
	}
	if !strings.Contains(out, `already has the key \"A\"`) {
		t.Fatalf("output = %s, want the refusal of C by the stored key", out)
	}
	if got.CorrelationKey != "A" {
		t.Fatalf("key = %q after both", got.CorrelationKey)
	}

	// A key given at the start is the key; asking for it again is fine, for
	// another is not.
	r.defineWF("started", `correlate("S"); let m = "same"; try { correlate("T"); } catch (e) { m = e.message; } return m;`)
	s, err := r.eng.Start(context.Background(), r.tenant.ID, StartSpec{Definition: "started", Input: json.RawMessage(`null`), Key: "S"})
	if err != nil {
		t.Fatal(err)
	}
	done := r.waitStatus(s.ID, StatusCompleted, wait)
	if !strings.Contains(r.outputOf(done), `already has the key \"S\"`) {
		t.Fatalf("output = %s", r.outputOf(done))
	}
}

// A malformed key is an error the script can catch, not a stored key.
func TestCorrelate_BadKeysAreCatchable(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `const bad = [7, "", "x".repeat(201), "a\nb"]; const out = []; for (const k of bad) { try { correlate(k); out.push("ok"); } catch (e) { out.push("refused"); } } return out;`)
	r.run()
	ag := r.startInstance("wf", `null`)
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if r.outputOf(got) != `["refused","refused","refused","refused"]` || got.CorrelationKey != "" {
		t.Fatalf("output = %s, key %q", r.outputOf(got), got.CorrelationKey)
	}
}

// The key is free when its holder ends, for a new instance to take; a signal
// by it then finds nobody.
func TestCorrelate_KeyIsFreeWhenTheHolderEnds(t *testing.T) {
	r := newRig(t, nil)
	r.defineWF("wf", `correlate(input.k); return signal("go");`)
	r.run()
	a := r.startInstance("wf", `{"k":"K"}`)
	r.waitStatus(a.ID, StatusWaiting, wait)
	r.mustSend(a.ID, "go", `{}`)
	r.waitStatus(a.ID, StatusCompleted, wait)
	if _, err := r.eng.Signal(context.Background(), r.tenant.ID, SignalSpec{Definition: "wf", Key: "K", Name: "go"}); err == nil {
		t.Fatal("a signal by the key of an ended instance found one")
	}
	b := r.startInstance("wf", `{"k":"K"}`)
	if w := r.waitStatus(b.ID, StatusWaiting, wait); w.CorrelationKey != "K" {
		t.Fatalf("key of the new instance = %q", w.CorrelationKey)
	}
}

// The simulator runs correlate() as the engine does for a lone instance: the
// key is checked for shape (so a catch block is exercised by a scenario) and
// nothing else happens.
func TestCorrelate_SimulatorMatchesTheEngine(t *testing.T) {
	const code = `
let bad = "none";
try { correlate(7); } catch (e) { bad = "refused"; }
correlate(input.k);
correlate(input.k);
return { bad };`
	r := newRig(t, nil)
	r.defineWF("wf", code)
	r.run()
	ag := r.startInstance("wf", `{"k":"INV-1"}`)
	eng := r.waitStatus(ag.ID, StatusCompleted, wait)

	sc := &scenario.Scenario{Name: "parity", Definition: json.RawMessage(`{"id":"wf","kind":"workflow"}`), Input: json.RawMessage(`{"k":"INV-1"}`)}
	rep, err := Simulate(context.Background(), newSimRig(t).opts, SimulationInput{Scenario: sc, Definition: Definition{ID: "wf", Kind: KindWorkflow, Code: code}})
	if err != nil {
		t.Fatal(err)
	}
	sim := rep.Runs[0]
	if sim.Status != scenario.StatusCompleted {
		t.Fatalf("simulator: %s %q", sim.Status, sim.Failure)
	}
	if got, want := normJSON(t, string(sim.Output)), normJSON(t, *eng.Output); got != want {
		t.Fatalf("simulator output %s, engine output %s", got, want)
	}
	if len(sim.Effects) != 0 {
		t.Fatalf("effects = %v: correlate() is the instance's own bookkeeping, not an effect", sim.Effects)
	}
}
