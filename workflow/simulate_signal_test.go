package workflow

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

func signalRun(t *testing.T, file string) scenario.Result {
	t.Helper()
	res := wfRun(t, newSimRig(t), file)
	if res.Expect == nil || !res.Expect.Passed {
		t.Fatalf("%s: status %s failure %q checks %+v", file, res.Status, res.Failure, res.Expect)
	}
	return res
}

func wantEntry(t *testing.T, e scenario.SignalEntry, atMs int64, consumed bool, consumedAtMs int64) {
	t.Helper()
	if e.AtMs != atMs || e.Consumed != consumed {
		t.Errorf("entry %+v, want at %d consumed %v", e, atMs, consumed)
	}
	if consumed && (e.ConsumedAtMs == nil || *e.ConsumedAtMs != consumedAtMs || e.Seq == nil || e.Index == nil) {
		t.Errorf("entry %+v, want consumed at %d by a call", e, consumedAtMs)
	}
	if !consumed && (e.ConsumedAtMs != nil || e.Seq != nil || e.Index != nil) {
		t.Errorf("entry %+v is unconsumed but names a call", e)
	}
}

func TestSimulateSignal_BeforeTheWait(t *testing.T) {
	res := signalRun(t, "signal_before_wait.yaml")
	if res.Duration.SimulatedMs != 0 {
		t.Errorf("simulated %d ms, want 0", res.Duration.SimulatedMs)
	}
	wantEntry(t, res.Signals[0], 0, true, 0)
}

func TestSimulateSignal_AfterTheWait(t *testing.T) {
	res := signalRun(t, "signal_after_wait.yaml")
	const h36 = 36 * 3600 * 1000
	if res.Duration.SimulatedMs != h36 {
		t.Errorf("simulated %d ms, want %d", res.Duration.SimulatedMs, h36)
	}
	wantEntry(t, res.Signals[0], h36, true, h36)
}

func TestSimulateSignal_Timeout(t *testing.T) {
	res := signalRun(t, "signal_timeout.yaml")
	if res.Duration.SimulatedMs != 2*3600*1000 {
		t.Errorf("simulated %d ms, want 2 h", res.Duration.SimulatedMs)
	}
	wantEntry(t, res.Signals[0], 3*3600*1000, false, 0)
}

func TestSimulateSignal_Unanswered(t *testing.T) {
	res := signalRun(t, "signal_unanswered.yaml")
	if res.Status != scenario.StatusWaiting {
		t.Fatalf("status %s", res.Status)
	}
	wantEntry(t, res.Signals[0], 0, true, 0)
}

func TestSimulateSignal_FIFO(t *testing.T) {
	res := signalRun(t, "signal_fifo.yaml")
	if res.Duration.SimulatedMs != 3600*1000 {
		t.Errorf("simulated %d ms, want 1 h", res.Duration.SimulatedMs)
	}
	wantEntry(t, res.Signals[0], 2*3600*1000, false, 0)
	wantEntry(t, res.Signals[1], 3600*1000, true, 3600*1000)
	wantEntry(t, res.Signals[2], 3600*1000, true, 3600*1000)
	if *res.Signals[1].Index != 0 || *res.Signals[2].Index != 0 || *res.Signals[1].Seq != *res.Signals[2].Seq {
		// Both are the first gated call of their phase; the seq is the phase's.
		t.Logf("calls: %+v / %+v", res.Signals[1], res.Signals[2])
	}
}

// A signal that arrives exactly when the timeout ends is delivered: the
// engine's deadline job does nothing once a signal has been taken.
func TestSimulateSignal_TieGoesToTheSignal(t *testing.T) {
	sc := loadSim(t, "signal_timeout.yaml")
	sc.Signals[0].At = "2h"
	sc.Expect = nil
	res := newSimRig(t).one(sc, draftOf(t, sc), "")
	if !strings.Contains(string(res.Output), `"got":{"n":3}`) {
		t.Fatalf("output %s, want the signal", res.Output)
	}
}

// The payload is redacted before the script sees it, like every delivery.
func TestSimulateSignal_PayloadIsRedacted(t *testing.T) {
	r := newSimRig(t)
	r.opts.Redactor = newSecretRedactor(t, "hunter2-secret")
	sc := loadSim(t, "signal_before_wait.yaml")
	sc.Expect = nil
	sc.Signals[0].Payload = json.RawMessage(`{"n":"hunter2-secret"}`)
	res := r.one(sc, draftOf(t, sc), "")
	b, _ := json.Marshal(res)
	if strings.Contains(string(b), "hunter2-secret") || res.Status != scenario.StatusCompleted {
		t.Fatalf("status %s: the report holds the secret or the run failed: %s", res.Status, b)
	}
}

func TestSimulateSignal_UndeclaredNameIsRefused(t *testing.T) {
	sc := loadSim(t, "signal_before_wait.yaml")
	sc.Signals[0].Name = "gp"
	_, err := Simulate(context.Background(), newSimRig(t).opts, SimulationInput{Scenario: sc, Definition: draftOf(t, sc)})
	if err == nil || !strings.Contains(err.Error(), `"gp" is not a signal this workflow waits for`) {
		t.Fatalf("err = %v", err)
	}
}

func TestScenarioSignals_Validation(t *testing.T) {
	base := func(sig string) string {
		return "name: x\ndefinition: {id: w, kind: workflow, code: 'return 1;'}\ninput: null\nsignals:\n  - " + sig + "\n"
	}
	for sig, want := range map[string]string{
		`{ name: "bad name" }`:                     "signals[0].name",
		`{ name: go, payload: [1] }`:               "signals[0].payload",
		`{ name: go, payload: 3 }`:                 "signals[0].payload",
		`{ name: go, payload: null }`:              "signals[0].payload",
		`{ name: go, at: soon }`:                   "signals[0].at",
		`{ name: go, at: 400d }`:                   "365 days",
		`{ name: go, at: 36h, payload: { a: 1 } }`: "",
		`{ name: go, at: 300ms }`:                  "",
	} {
		sc, err := scenario.Parse([]byte(base(sig)))
		if err == nil {
			err = sc.Validate()
		}
		switch {
		case want == "" && err != nil:
			t.Errorf("%s: %v", sig, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%s: err = %v, want %q", sig, err, want)
		}
	}
	sc, err := scenario.Parse([]byte("name: x\nagent: a\ninput: hi\nllm: [{text: hi}]\nsignals: [{name: go}]\n"))
	if err == nil {
		err = sc.Validate()
	}
	if err == nil || !strings.Contains(err.Error(), "signals") {
		t.Errorf("an agent scenario with signals: %v", err)
	}
	d, _ := scenario.SignalAnswer{At: "36h"}.Arrival()
	if d != 36*time.Hour {
		t.Errorf("36h = %v", d)
	}
}

func sigScenario(t *testing.T, code string, sigs ...scenario.SignalAnswer) (*scenario.Scenario, Definition) {
	t.Helper()
	sc := &scenario.Scenario{
		Name: "x", Definition: json.RawMessage(`{"id":"wf","kind":"workflow"}`), Input: json.RawMessage(`null`), Signals: sigs,
	}
	return sc, Definition{ID: "wf", Kind: KindWorkflow, Code: code}
}

func jsonOf(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// What Engine.Signal turns away at the door a scenario must not send: the
// size counts the delivered value, HTML-escaped, against the call cap.
func TestSimulateSignal_RefusesWhatTheDoorWould(t *testing.T) {
	big := json.RawMessage(`{"k":"` + strings.Repeat("<", 50<<10) + `"}`)
	sc, d := sigScenario(t, `return signal("go");`, scenario.SignalAnswer{Name: "go", Payload: big})
	if _, err := Simulate(context.Background(), newSimRig(t).opts, SimulationInput{Scenario: sc, Definition: d}); err == nil ||
		!strings.Contains(err.Error(), "once delivered") || !strings.Contains(err.Error(), "262144") {
		t.Fatalf("50 KiB of '<': err = %v", err)
	}

	d.Limits.MaxResultBytes = 200
	sc.Signals[0].Payload = jsonOf(map[string]string{"k": strings.Repeat("x", 500)})
	if _, err := Simulate(context.Background(), newSimRig(t).opts, SimulationInput{Scenario: sc, Definition: d}); err == nil ||
		!strings.Contains(err.Error(), "over the 200 bytes") {
		t.Fatalf("Limits.MaxResultBytes 200: err = %v", err)
	}
}

// A 15 KiB payload of '<' is 90 KiB in the file's own JSON form and 15 KiB on
// the wire: the engine takes it, so validation must.
func TestScenarioSignals_SizeIsMeasuredUnescaped(t *testing.T) {
	sc, d := sigScenario(t, `return signal("go");`, scenario.SignalAnswer{Name: "go", Payload: jsonOf(map[string]string{"k": strings.Repeat("<", 15<<10)})})
	rep, err := Simulate(context.Background(), newSimRig(t).opts, SimulationInput{Scenario: sc, Definition: d})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Runs[0].Status != scenario.StatusCompleted {
		t.Fatalf("status %s %q", rep.Runs[0].Status, rep.Runs[0].Failure)
	}
}

// The script sees the payload redacted value by value, as the engine delivers
// it: a secret that is a number costs that one value, not the whole payload.
func TestSimulateSignal_RedactsValueByValue(t *testing.T) {
	r := newSimRig(t)
	r.opts.Redactor = newSecretRedactor(t, "4111111111")
	sc, d := sigScenario(t, `return signal("go");`, scenario.SignalAnswer{Name: "go", Payload: json.RawMessage(`{"card":4111111111,"ok":true}`)})
	res := r.one(sc, d, "")
	if res.Status != scenario.StatusCompleted || normJSON(t, string(res.Output)) != `{"card":"[REDACTED]","ok":true}` {
		t.Fatalf("status %s output %s", res.Status, res.Output)
	}
}

func manySignals(name string, n int) []scenario.SignalAnswer {
	out := make([]scenario.SignalAnswer, n)
	for i := range out {
		out[i] = scenario.SignalAnswer{Name: name}
	}
	return out
}

// The door holds 100 signals nothing has taken. The 101st is refused, except
// the one a waiting instance takes straight off the door.
func TestSimulateSignal_BufferCap(t *testing.T) {
	const code = `if (when("never", input)) { signal("other"); } return signal("go", { timeout: ms("1h") });`
	run := func(sigs []scenario.SignalAnswer) scenario.Result {
		sc, d := sigScenario(t, code, sigs...)
		return newSimRig(t).one(sc, d, "")
	}

	res := run(manySignals("other", 101))
	if res.Status != scenario.StatusError || !strings.Contains(res.Failure, "signals[100]") || !strings.Contains(res.Failure, "100 signals") {
		t.Fatalf("101 buffered: %s %q", res.Status, res.Failure)
	}
	if res = run(manySignals("other", 100)); res.Status != scenario.StatusCompleted {
		t.Fatalf("100 buffered: %s %q", res.Status, res.Failure)
	}
	// The instance waits for "go" when it arrives: it never sits in the buffer.
	sigs := append(manySignals("other", 100), scenario.SignalAnswer{Name: "go", At: "30m"})
	if res = run(sigs); res.Status != scenario.StatusCompleted || string(res.Output) != `{}` {
		t.Fatalf("the awaited signal at 100 held: %s %q %s", res.Status, res.Failure, res.Output)
	}
	// Arriving before the wait it is buffered like any other, and refused.
	sigs = append(manySignals("other", 100), scenario.SignalAnswer{Name: "go"})
	if res = run(sigs); res.Status != scenario.StatusError {
		t.Fatalf("a 101st that nobody waits for: %s %q", res.Status, res.Failure)
	}
}
