package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/goja"
)

// The whole suspend design rests on one goja behaviour: an interrupt is
// uncatchable, so neither catch nor finally runs. Pinned directly, so a goja
// upgrade that changed it fails here and not as a double side effect.
func TestGojaInterruptSkipsCatchAndFinally(t *testing.T) {
	rt := goja.New()
	var hit []string
	_ = rt.Set("stop", func() { rt.Interrupt("stopped") })
	_ = rt.Set("mark", func(s string) { hit = append(hit, s) })
	_, err := rt.RunString(`try { stop(); mark("after") } catch (e) { mark("catch") } finally { mark("finally") }`)
	var ie *goja.InterruptedError
	if !errors.As(err, &ie) || ie.Value() != "stopped" {
		t.Fatalf("err = %v, want InterruptedError(stopped)", err)
	}
	if len(hit) != 0 {
		t.Errorf("code ran after the interrupt: %v", hit)
	}
}

func sleepSandbox() *Sandbox { return New(SleepPack()) }

func exec(s *Sandbox, code string) (string, json.RawMessage, error) {
	return s.ExecuteTurnContext(context.Background(), code, nil)
}

func TestSleepSuspendsAndSkipsCatchAndFinally(t *testing.T) {
	s := sleepSandbox()
	_, ret, err := exec(s, `try { sleep(5000) } catch (e) { state.c = 1 } finally { state.f = 1 }`)
	var susp *Suspension
	if !errors.As(err, &susp) {
		t.Fatalf("err = %v, want *Suspension", err)
	}
	if ret != nil {
		t.Errorf("ret = %s, want nil so state is unchanged", ret)
	}
	if susp.Reason != SuspendSleep || susp.Call.Name != "sleep" || susp.Call.Index != 0 {
		t.Errorf("suspension = %+v", susp)
	}
	var p SleepPayload
	if err := json.Unmarshal(susp.Payload, &p); err != nil || p.Ms != 5000 || !p.Until.After(time.Now()) {
		t.Errorf("payload = %s (%v)", susp.Payload, err)
	}
	if got := susp.Error(); got != "script suspended (sleep) at sleep" {
		t.Errorf("Error() = %q", got)
	}
	// The sandbox is not poisoned: no leftover interrupt, no leftover suspension.
	if logs, ret := turn(t, s, `state.ok = 1; log("fine")`); logs != "fine" || string(ret) != `{"ok":1}` {
		t.Errorf("next turn: %q %s", logs, ret)
	}
}

func TestSuspensionBeatsTheExecTimeout(t *testing.T) {
	s := sleepSandbox()
	s.SetExecTimeout(30 * time.Millisecond)
	// Busy-wait past the timeout is not what is tested; the timer fires
	// while the suspension is already recorded.
	s.Func(FuncSpec{Name: "slow", Class: Compute, Handler: func(Call) (any, error) {
		time.Sleep(60 * time.Millisecond)
		return nil, Suspend(SuspendSleep, SleepPayload{Ms: 1})
	}})
	_, _, err := exec(s, `slow()`)
	var susp *Suspension
	if !errors.As(err, &susp) {
		t.Fatalf("err = %v, want *Suspension even though the timeout fired", err)
	}
	if _, ret := turn(t, s, `state.ok = 1`); string(ret) != `{"ok":1}` {
		t.Errorf("sandbox left interrupted: %s", ret)
	}
}

func TestSuspensionInsideForEachStopsTheScript(t *testing.T) {
	s := sleepSandbox()
	var ran int
	s.Func(FuncSpec{Name: "tick", Class: Compute, Handler: func(Call) (any, error) { ran++; return nil, nil }})
	_, _, err := exec(s, `[1,2,3].forEach(function (i) { tick(); if (i == 1) sleep(5000); tick() }); tick()`)
	if !errors.As(err, new(*Suspension)) {
		t.Fatalf("err = %v", err)
	}
	if ran != 1 {
		t.Errorf("tick ran %d times, want 1: the script went on after the suspension", ran)
	}
}

func TestCancelledContextOutranksASuspension(t *testing.T) {
	s := sleepSandbox()
	ctx, cancel := context.WithCancel(context.Background())
	s.Func(FuncSpec{Name: "cut", Class: Compute, Handler: func(Call) (any, error) {
		cancel()
		time.Sleep(50 * time.Millisecond) // let the watcher interrupt first
		return nil, Suspend(SuspendSleep, SleepPayload{Ms: 1})
	}})
	_, _, err := s.ExecuteTurnContext(ctx, `cut()`, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled: the stored script must re-run, not suspend", err)
	}
}

func TestSleepResolvedWokeReturnsAndAdvancesTheClock(t *testing.T) {
	s := sleepSandbox()
	at := time.UnixMilli(1_700_000_100_000)
	s.SetDeterminism(&Determinism{Start: time.UnixMilli(1_700_000_000_000), Seed: 1})
	s.SetResolutions(map[int]Resolution{0: {Kind: "woke", At: at}})
	logs, _, err := exec(s, `sleep(60000); log(Date.now() >= `+itoa(at.UnixMilli())+`)`)
	if err != nil || logs != "true" {
		t.Fatalf("logs %q err %v", logs, err)
	}
	// Resolutions are consumed by one execution.
	s.SetDeterminism(&Determinism{Start: time.UnixMilli(1_700_000_000_000), Seed: 1})
	if _, _, err := exec(s, `sleep(60000)`); !errors.As(err, new(*Suspension)) {
		t.Errorf("a stale resolution outlived its execution: %v", err)
	}
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestShortSleepRunsInline(t *testing.T) {
	s := sleepSandbox()
	start := time.Now()
	logs, _, err := exec(s, `sleep(10); log("done")`)
	if err != nil || logs != "done" {
		t.Fatalf("logs %q err %v", logs, err)
	}
	if time.Since(start) < 10*time.Millisecond {
		t.Error("inline sleep did not wait")
	}
}

func TestInlineSleepAdvancesTheVirtualClock(t *testing.T) {
	s := sleepSandbox()
	s.SetDeterminism(&Determinism{Start: time.UnixMilli(1000), Seed: 1})
	logs, _, err := exec(s, `var a = Date.now(); sleep(20); log(Date.now() - a)`)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.TrimSpace(logs); n != "21" {
		// 20ms of sleep plus the one tick between the two reads.
		t.Errorf("elapsed = %s, want 21", n)
	}
}

func TestSleepRejectsBadDurations(t *testing.T) {
	for _, arg := range []string{`-1`, `NaN`, `Infinity`, `"x"`, `3e9`, ``} {
		s := sleepSandbox()
		logs, _, err := exec(s, `try { sleep(`+arg+`) } catch (e) { log(e.message) }`)
		if err != nil || !strings.Contains(logs, "sleep: ms must be") {
			t.Errorf("sleep(%s): logs %q err %v", arg, logs, err)
		}
	}
}

func TestSleepHasItsOwnPromptAndHelp(t *testing.T) {
	p := SleepPack()
	if !strings.Contains(p.Prompt, "declare function sleep(ms: number): void;") {
		t.Errorf("prompt = %q", p.Prompt)
	}
	if _, ok := p.HelpEntries["sleep"]; !ok {
		t.Error("no help entry")
	}
	if strings.Contains(New().SystemPrompt(), "sleep(") {
		t.Error("sleep leaked into the core prompt")
	}
}

func TestAskAnsweredReturnsTheValueAndInvalidThrows(t *testing.T) {
	q := `ask({type:"questions", questions:[{id:"a", question:"Which?", options:["x","y"]}]})`
	s := New(InputPack(SuspendForInput()))
	_, _, err := exec(s, `state.r = `+q)
	var susp *Suspension
	if !errors.As(err, &susp) || susp.Reason != SuspendInput {
		t.Fatalf("err = %v, want an input suspension", err)
	}
	var req InputRequestData
	if err := json.Unmarshal(susp.Payload, &req); err != nil || req.InputType != "questions" || len(req.Questions) != 1 {
		t.Fatalf("payload = %s (%v)", susp.Payload, err)
	}
	if !strings.Contains(string(susp.Payload), `"inputType":"questions"`) {
		t.Errorf("payload is not lowerCamel: %s", susp.Payload)
	}

	s.SetResolutions(map[int]Resolution{0: {Kind: "answered", Value: json.RawMessage(`{"a":"y"}`)}})
	_, ret, err := exec(s, `state.r = `+q+`.a`)
	if err != nil || string(ret) != `{"r":"y"}` {
		t.Fatalf("ret %s err %v", ret, err)
	}

	s.SetResolutions(map[int]Resolution{0: {Kind: "answered", Value: json.RawMessage(`{"a":"zzz"}`)}})
	logs, _, err := exec(s, `try { `+q+` } catch (e) { log(e.message) }`)
	if err != nil || !strings.Contains(logs, "did not answer the questions as asked") {
		t.Errorf("logs %q err %v", logs, err)
	}

	s.SetResolutions(map[int]Resolution{0: {Kind: "answered", Value: json.RawMessage(`true`)}})
	_, ret, err = exec(s, `state.ok = ask({type:"confirm", message:"sure?"})`)
	if err != nil || string(ret) != `{"ok":true}` {
		t.Errorf("confirm: ret %s err %v", ret, err)
	}
}

func approvalSandbox(policy Policy, ran *int) *Sandbox {
	s := New()
	s.SetPolicy(policy)
	s.SetGate(GateConfig{Approvals: SuspendingApprovals()})
	s.SetSession(Session{ID: "sess", Seq: 7})
	s.Func(echo("danger", Write, ran))
	return s
}

func TestSuspendingApprovalsSuspendsThenGrantedRunsOnceAndRemembers(t *testing.T) {
	var ran int
	s := approvalSandbox(approveAll(), &ran)
	_, _, err := exec(s, `danger()`)
	var susp *Suspension
	if !errors.As(err, &susp) || susp.Reason != SuspendApproval {
		t.Fatalf("err = %v", err)
	}
	if ran != 0 || susp.Call != (CallRef{Seq: 7, Index: 0, Name: "danger"}) {
		t.Errorf("ran %d, call %+v", ran, susp.Call)
	}
	var p ApprovalPayload
	if err := json.Unmarshal(susp.Payload, &p); err != nil || p.Func != "danger" || p.Class != "write" || p.Question == "" || p.Reason != "needs approval" {
		t.Errorf("payload %s (%v)", susp.Payload, err)
	}
	if !strings.Contains(string(susp.Payload), `"question"`) {
		t.Errorf("payload tags: %s", susp.Payload)
	}

	s.SetResolutions(map[int]Resolution{0: {Kind: "granted"}})
	if logs, _, err := exec(s, `log(danger())`); err != nil || logs != "ran danger" || ran != 1 {
		t.Fatalf("logs %q err %v ran %d", logs, err, ran)
	}
	// The grant outlives the resolution: the next script is not asked again.
	if logs, _, err := exec(s, `log(danger())`); err != nil || logs != "ran danger" || ran != 2 {
		t.Errorf("grant not stored: logs %q err %v ran %d", logs, err, ran)
	}
}

func TestSuspendingApprovalsDeniedIsACatchableErrorWithTheReason(t *testing.T) {
	var ran int
	s := approvalSandbox(approveAll(), &ran)
	s.SetResolutions(map[int]Resolution{0: {Kind: "denied", Reason: "not on a Friday"}})
	logs, _, err := exec(s, `try { danger() } catch (e) { log(e.message) }`)
	if err != nil || ran != 0 {
		t.Fatalf("err %v ran %d", err, ran)
	}
	if !strings.Contains(logs, "the user declined this") || !strings.HasSuffix(logs, ": not on a Friday") {
		t.Errorf("message = %q", logs)
	}
}

// --- fatal, uncatchable errors from a failed record -----------------------

type failingAfter struct{ err error }

func (f failingAfter) Before(context.Context, Call) (any, bool, error) { return nil, false, nil }
func (f failingAfter) After(context.Context, Call, any, error) error   { return f.err }

func TestAfterFailureOnAWriteIsFatalAndUncatchable(t *testing.T) {
	var ran int
	s := New()
	s.SetGate(GateConfig{Observer: failingAfter{errors.New("disk full")}})
	s.Func(echo("w", Write, &ran))
	_, ret, err := exec(s, `try { w(); state.after = 1 } catch (e) { state.caught = 1 } finally { state.f = 1 }`)
	if err == nil || ret != nil {
		t.Fatalf("err %v ret %s", err, ret)
	}
	for _, want := range []string{"w ran, but its result could not be recorded", "disk full", "not run twice", "State is unchanged"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if errors.As(err, new(*Suspension)) {
		t.Error("a fatal error must not look like a suspension")
	}
	if _, ret := turn(t, s, `state.ok = 1`); string(ret) != `{"ok":1}` {
		t.Errorf("sandbox left interrupted: %s", ret)
	}
}

func TestAfterFailureOnARead(t *testing.T) {
	var ran int
	var events []Event
	s := New()
	s.SetOnEvent(func(e Event) { events = append(events, e) })
	s.SetGate(GateConfig{Observer: failingAfter{errors.New("disk full")}})
	s.Func(echo("r", Read, &ran))
	if logs := run(t, s, `log(r())`); logs != "ran r" {
		t.Errorf("logs = %q", logs)
	}
	var warned bool
	for _, e := range events {
		warned = warned || (e.Kind == EventWarning && strings.Contains(e.Detail, "disk full"))
	}
	if !warned {
		t.Error("no warning event for the unrecorded read")
	}
}

func TestSuspendErrorFromAHandlerSkipsAfter(t *testing.T) {
	obs := &fakeObserver{}
	s := New()
	s.SetGate(GateConfig{Observer: obs})
	s.Func(FuncSpec{Name: "h", Class: Compute, Handler: func(Call) (any, error) {
		return nil, Suspend(SuspendInput, map[string]any{"q": 1})
	}})
	_, _, err := exec(s, `h()`)
	if !errors.As(err, new(*Suspension)) || obs.after != 0 {
		t.Errorf("err %v, after %d", err, obs.after)
	}
}

// The question and targets are not always enough to decide on: a mail body
// is neither. The arguments ride along so the approver sees what would run.
func TestSuspendingApprovalsPayloadCarriesTheArguments(t *testing.T) {
	var ran int
	s := approvalSandbox(approveAll(), &ran)
	_, _, err := exec(s, `danger("to@example.com", {body: "hi", n: 2})`)
	var susp *Suspension
	if !errors.As(err, &susp) {
		t.Fatalf("err = %v", err)
	}
	var p ApprovalPayload
	if err := json.Unmarshal(susp.Payload, &p); err != nil {
		t.Fatal(err)
	}
	var args []any
	if err := json.Unmarshal(p.Args, &args); err != nil || len(args) != 2 || args[0] != "to@example.com" {
		t.Fatalf("args %s (%v)", p.Args, err)
	}
	if m, _ := args[1].(map[string]any); m["body"] != "hi" || m["n"] != float64(2) {
		t.Errorf("args %s", p.Args)
	}
}

// A Sensitive function's arguments may be the secret itself, and the payload
// is stored in the log and shown to a person, so it carries none.
func TestSuspendingApprovalsPayloadOmitsArgumentsOfASensitiveSpec(t *testing.T) {
	s := New()
	s.SetPolicy(approveAll())
	s.SetGate(GateConfig{Approvals: SuspendingApprovals()})
	s.SetSession(Session{ID: "sess", Seq: 7})
	s.Func(FuncSpec{Name: "login", Class: Write, Sensitive: true, Handler: func(Call) (any, error) { return nil, nil }})
	_, _, err := exec(s, `login("hunter2")`)
	var susp *Suspension
	if !errors.As(err, &susp) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(string(susp.Payload), "hunter2") || strings.Contains(string(susp.Payload), `"args"`) {
		t.Errorf("payload of a Sensitive call carries its arguments: %s", susp.Payload)
	}
}
