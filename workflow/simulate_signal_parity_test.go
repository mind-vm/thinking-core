package workflow

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// One workflow, once in the engine fed through Engine.Signal and once in the
// simulator fed by the scenario: same output, same stages. A simulation that
// passes where production breaks is worse than none.
//
// The code waits for "gate" first so that "go" can be sent while the instance
// waits for something else: the engine buffers it, and signal("go") takes it
// at commit without ever waiting. That is the deterministic way to get "before
// the wait" in the engine; sending right after the start would race the wait.
const signalParityCode = `
stage("start");
signal("gate");
stage("gated");
const p = signal("go", { timeout: 300 });
stage("end");
return { p };`

type engineSend struct{ name, payload string }

func signalParity(t *testing.T, name string, sends []engineSend, afterGate []engineSend, sims []scenario.SignalAnswer) {
	t.Run(name, func(t *testing.T) {
		r := newRig(t, nil)
		r.defineWF("wf", signalParityCode)
		r.run()
		ag := r.startInstance("wf", `null`)
		r.waitStatus(ag.ID, StatusWaiting, wait)
		for _, s := range sends {
			r.mustSend(ag.ID, s.name, s.payload)
		}
		if len(afterGate) > 0 {
			// Past the gate the instance waits for "go", and these arrive then.
			r.mustSend(ag.ID, "gate", `{}`)
			eventually(t, "the wait for go", wait, func() bool {
				a, err := r.eng.Get(context.Background(), r.tenant.ID, ag.ID)
				return err == nil && a.Status == StatusWaiting && len(r.eventTypes(ag.ID, "stage")) == 2
			})
			for _, s := range afterGate {
				r.mustSend(ag.ID, s.name, s.payload)
			}
		} else {
			r.mustSend(ag.ID, "gate", `{}`)
		}
		eng := r.waitStatus(ag.ID, StatusCompleted, wait)
		engStages := stageNames(r.eventTypes(ag.ID, "stage"))

		sc := &scenario.Scenario{
			Name: "parity", Definition: json.RawMessage(`{"id":"wf","kind":"workflow"}`), Input: json.RawMessage(`null`),
			Signals: sims,
		}
		d := Definition{ID: "wf", Kind: KindWorkflow, Code: signalParityCode}
		rep, err := Simulate(context.Background(), newSimRig(t).opts, SimulationInput{Scenario: sc, Definition: d})
		if err != nil {
			t.Fatal(err)
		}
		sim := rep.Runs[0]
		if sim.Status != scenario.StatusCompleted {
			t.Fatalf("simulator: %s %q", sim.Status, sim.Failure)
		}
		if eng.Output == nil {
			t.Fatal("engine: no output")
		}
		if got, want := normJSON(t, string(sim.Output)), normJSON(t, *eng.Output); got != want {
			t.Fatalf("simulator output %s\nengine output    %s", got, want)
		}
		if got := strings.Join(sim.Stages, ","); got != engStages {
			t.Fatalf("simulator stages %q, engine stages %q", got, engStages)
		}
		t.Logf("both: %s after stages %s", *eng.Output, engStages)
	})
}

func normJSON(t *testing.T, raw string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func TestSignal_SimulatorAndEngineAgree(t *testing.T) {
	gate := scenario.SignalAnswer{Name: "gate"}
	// Before the wait: sent while the instance waits for the gate.
	signalParity(t, "before the wait", []engineSend{{"go", `{"n":1}`}}, nil,
		[]scenario.SignalAnswer{gate, {Name: "go", Payload: json.RawMessage(`{"n":1}`)}})
	// After the wait: sent once it waits for "go" itself.
	signalParity(t, "after the wait", nil, []engineSend{{"go", `{"n":2}`}},
		[]scenario.SignalAnswer{gate, {Name: "go", Payload: json.RawMessage(`{"n":2}`), At: "100ms"}})
	// Nothing arrives within 300 ms: the engine's deadline job and the
	// simulator's clock both end the wait with null. The simulated signal
	// arrives later than the timeout, which is the same thing as never.
	signalParity(t, "timeout", nil, nil,
		[]scenario.SignalAnswer{gate, {Name: "go", Payload: json.RawMessage(`{"n":3}`), At: "10m"}})
	// No signal at all.
	signalParity(t, "never", nil, nil, []scenario.SignalAnswer{gate})
}

// A secret that is a number is redacted in that one value, in the engine and
// in the simulator alike; the script sees the rest of the payload.
func TestSignal_RedactionParity(t *testing.T) {
	const code = `return signal("go");`
	const want = `{"card":"[REDACTED]","ok":true}`
	r := newRig(t, func(o *Options) { o.Redactor = newSecretRedactor(t, "4111111111") })
	r.defineWF("wf", code)
	r.run()
	ag := r.startInstance("wf", `null`)
	r.waitStatus(ag.ID, StatusWaiting, wait)
	r.mustSend(ag.ID, "go", `{"card":4111111111,"ok":true}`)
	eng := r.waitStatus(ag.ID, StatusCompleted, wait)
	if got := normJSON(t, r.outputOf(eng)); got != want {
		t.Fatalf("engine output %s, want %s", got, want)
	}
	so := newSimRig(t)
	so.opts.Redactor = newSecretRedactor(t, "4111111111")
	sc, d := sigScenario(t, code, scenario.SignalAnswer{Name: "go", Payload: json.RawMessage(`{"card":4111111111,"ok":true}`)})
	if got := normJSON(t, string(so.one(sc, d, "").Output)); got != want {
		t.Fatalf("simulator output %s, want %s", got, want)
	}
}
