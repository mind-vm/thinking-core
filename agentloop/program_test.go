package agentloop_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentloopmem"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
)

// neverThinks is the property a program run stands on: the model is not
// asked, whatever happens to the run.
type neverThinks struct{ t *testing.T }

func (n neverThinks) Name() string { return "never" }
func (n neverThinks) Complete(context.Context, llm.CompletionRequest) (llm.CompletionResponse, error) {
	n.t.Fatal("a program run called the model")
	return llm.CompletionResponse{}, nil
}
func (n neverThinks) Stream(context.Context, llm.CompletionRequest, func(string)) (llm.CompletionResponse, error) {
	n.t.Fatal("a program run called the model")
	return llm.CompletionResponse{}, nil
}

// failCompactor fails the test when asked: a program run has no use for the
// history, so compacting it would pay a model call for nothing.
type failCompactor struct{ t *testing.T }

func (f failCompactor) Compact(context.Context, []llm.Message) (agentloop.CompactResult, error) {
	f.t.Fatal("a program run compacted its history")
	return agentloop.CompactResult{}, nil
}

// eventBuilder gives scripts a counted read and an event wait that returns
// whatever the host delivered.
type eventBuilder struct{ w *world }

func (b eventBuilder) Build(_ context.Context, _ agentloop.Session, _ agentloop.Scope, onEvent sandbox.OnEvent) (*sandbox.Sandbox, func(), error) {
	sb := sandbox.New()
	if onEvent != nil {
		sb.SetOnEvent(onEvent)
	}
	sb.SetGate(sandbox.GateConfig{Approvals: sandbox.SuspendingApprovals()})
	sb.Func(sandbox.FuncSpec{Name: "readThing", Class: sandbox.Read, Handler: func(sandbox.Call) (any, error) {
		return map[string]any{"n": b.w.hit("readThing")}, nil
	}})
	sb.Func(sandbox.FuncSpec{Name: "review", Class: sandbox.Read, Handler: func(c sandbox.Call) (any, error) {
		if _, ok := c.Resolved(); ok {
			return true, nil
		}
		return nil, sandbox.Suspend(sandbox.SuspendReview, sandbox.ApprovalPayload{Func: "review", Question: "ok?"})
	}})
	sb.Func(sandbox.FuncSpec{Name: "waitEvent", Class: sandbox.Read, Handler: func(c sandbox.Call) (any, error) {
		if r, ok := c.Resolved(); ok && r.Kind == "delivered" {
			var v any
			_ = json.Unmarshal(r.Value, &v)
			return v, nil
		}
		return nil, sandbox.Suspend(sandbox.SuspendEvent, map[string]any{"for": "child"})
	}})
	// Needs approval first (the policy asks for every Write), then waits for
	// an event: one call index, two suspensions.
	sb.Func(sandbox.FuncSpec{Name: "gatedWait", Class: sandbox.Write, Handler: func(c sandbox.Call) (any, error) {
		if r, ok := c.Resolved(); ok && r.Kind == "delivered" {
			var v any
			_ = json.Unmarshal(r.Value, &v)
			return v, nil
		}
		return nil, sandbox.Suspend(sandbox.SuspendEvent, map[string]any{"for": "child"})
	}})
	return sb, func() {}, nil
}

func programRig(t *testing.T) (*stepRig, *world) {
	w := newWorld()
	r := newStepRig()
	r.fake = nil
	r.cfg.LLM = neverThinks{t}
	r.cfg.SandboxBuilder = eventBuilder{w}
	r.cfg.CallCache = sandbox.NewMemoryCallCache()
	return r, w
}

func startProgram(t *testing.T, r *stepRig, script string) (agentloop.StepResult, error) {
	t.Helper()
	return r.step(t, agentloop.StepRequest{Message: `{"in":1}`, Script: script})
}

func kindOf(t *testing.T, s agentloop.RunStep) string {
	t.Helper()
	var a struct {
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal(s.ToolArgs, &a)
	return a.Kind
}

func TestProgram_SuccessWritesUserScriptAndResponseOnly(t *testing.T) {
	r, _ := programRig(t)
	res, err := startProgram(t, r, `answer("done")`)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != agentloop.OutcomeAnswered || res.Status != "completed" || res.FinalText != "done" || res.Phase != agentloop.PhaseAct {
		t.Fatalf("result %+v", res)
	}
	all := r.steps.All("s1")
	if got := stepTypes(all); !reflect.DeepEqual(got, []string{"user", "execute_js", "response"}) {
		t.Fatalf("types %v", got)
	}
	if all[0].Content != `{"in":1}` || all[1].Content != `answer("done")` {
		t.Errorf("contents %q %q", all[0].Content, all[1].Content)
	}
	if kindOf(t, all[1]) != "program" || kindOf(t, all[0]) != "program" {
		t.Errorf("kinds %q %q, want program on the user and script steps", kindOf(t, all[0]), kindOf(t, all[1]))
	}
	var a struct {
		ClockMs int64  `json:"clock_ms"`
		Seed    uint64 `json:"seed"`
	}
	_ = json.Unmarshal(all[1].ToolArgs, &a)
	if a.ClockMs == 0 || a.Seed == 0 {
		t.Errorf("the script's clock and seed are not pinned: %s", all[1].ToolArgs)
	}
	// The run is over: asking again is not a request to think.
	if _, err := r.step(t, agentloop.StepRequest{}); !errors.Is(err, agentloop.ErrNoOpenRun) {
		t.Errorf("Step on an ended program run: %v", err)
	}
}

func TestProgram_NoAnswerEndsWithAnEmptyResponse(t *testing.T) {
	r, _ := programRig(t)
	res, err := startProgram(t, r, `state.x = 1`)
	if err != nil || res.Outcome != agentloop.OutcomeAnswered || res.FinalText != "" {
		t.Fatalf("%+v %v", res, err)
	}
	if snap := string(r.sessions.Snapshot("s1")); !strings.Contains(snap, `"x"`) {
		t.Errorf("state was not persisted: %s", snap)
	}
}

func TestProgram_AThrowEndsTheRunWithAnError(t *testing.T) {
	r, _ := programRig(t)
	res, err := startProgram(t, r, `throw new Error("boom")`)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v, want the script's error", err)
	}
	if res.Outcome != agentloop.OutcomeFailed || res.Status != "error" {
		t.Fatalf("result %+v", res)
	}
	all := r.steps.All("s1")
	if got := stepTypes(all); !reflect.DeepEqual(got, []string{"user", "execute_js", "error"}) {
		t.Fatalf("types %v, want no result step", got)
	}
	if !strings.Contains(all[2].Content, "boom") || strings.Contains(all[2].Content, "RETRY HINT") {
		t.Errorf("error content %q", all[2].Content)
	}
}

// An agent's answer() after log() is held back so the model can read the
// logs; nobody reads a program's.
func TestProgram_AnswerWithLogIsNotHeld(t *testing.T) {
	r, _ := programRig(t)
	res, err := startProgram(t, r, `log("seen"); answer("x")`)
	if err != nil || res.Outcome != agentloop.OutcomeAnswered || res.FinalText != "x" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestProgram_AnswerCheckBudgetNoticeAndUserOutputDoNotApply(t *testing.T) {
	r, _ := programRig(t)
	r.cfg.AnswerCheck = func(context.Context, agentloop.AnswerCheckInput) (string, error) {
		t.Error("AnswerCheck ran on a program")
		return "fix it", nil
	}
	r.cfg.BudgetNotice = true
	r.cfg.MaxIterations = 2
	r.cfg.UserOutput = true
	res, err := startProgram(t, r, `answer("x")`)
	if err != nil || res.Outcome != agentloop.OutcomeAnswered || res.FinalText != "x" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestProgram_EventSuspendResumesFromTheTopWithCallsReplayed(t *testing.T) {
	r, w := programRig(t)
	res, err := startProgram(t, r, `const a = readThing(); const v = waitEvent(); answer(JSON.stringify([a.n, v.out]))`)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != agentloop.OutcomeSuspended || res.Suspend == nil || res.Suspend.Reason != sandbox.SuspendEvent {
		t.Fatalf("result %+v", res)
	}
	if got := stepTypes(r.steps.All("s1")); !reflect.DeepEqual(got, []string{"user", "execute_js", "suspend"}) {
		t.Fatalf("types %v", got)
	}
	again, err := r.step(t, agentloop.StepRequest{})
	if !errors.Is(err, agentloop.ErrRunSuspended) || again.Outcome != agentloop.OutcomeSuspended {
		t.Fatalf("a Step on the waiting run: %+v, %v", again, err)
	}

	done, err := r.step(t, agentloop.StepRequest{Resume: &agentloop.Resume{
		Call: res.Suspend.Call, Kind: agentloop.ResumeDelivered, Value: json.RawMessage(`{"out":"SECRET-CHILD-OUTPUT"}`),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if done.Outcome != agentloop.OutcomeAnswered || done.FinalText != `[1,"SECRET-CHILD-OUTPUT"]` {
		t.Fatalf("resumed: %+v", done)
	}
	all := r.steps.All("s1")
	if got := stepTypes(all); !reflect.DeepEqual(got, []string{"user", "execute_js", "suspend", "resume", "response"}) {
		t.Errorf("types %v, want no result step", got)
	}
	if w.count("readThing") != 1 {
		t.Errorf("readThing ran %d times over the wait, want 1", w.count("readThing"))
	}
	for _, s := range all {
		if s.StepType == "resume" && strings.Contains(s.Content, "SECRET") {
			t.Errorf("the resume step's content carries the delivered value: %q", s.Content)
		}
	}
}

// A crash after the script was stored and before anything ran: the next
// Step runs what was stored, and the model stays out of it.
func TestProgram_CrashReplayRunsTheStoredScriptWithoutThinking(t *testing.T) {
	r, _ := programRig(t)
	ctx := context.Background()
	prog := json.RawMessage(`{"kind":"program","clock_ms":1000,"seed":7}`)
	for _, s := range []agentloop.RunStep{
		{StepType: "user", Content: `{}`, ToolArgs: json.RawMessage(`{"kind":"program"}`)},
		{StepType: "execute_js", Content: `answer("replayed")`, ToolArgs: prog},
	} {
		s.SessionID, s.RunID = "s1", "run_crash"
		if _, err := r.steps.Append(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	res, err := r.step(t, agentloop.StepRequest{})
	if err != nil || res.Outcome != agentloop.OutcomeAnswered || res.FinalText != "replayed" {
		t.Fatalf("%+v %v", res, err)
	}
}

// A crash between the user step and the script leaves nothing to run. The
// run ends rather than reaching Think.
func TestProgram_RunWithoutItsScriptFailsInsteadOfThinking(t *testing.T) {
	r, _ := programRig(t)
	if _, err := r.steps.Append(context.Background(), agentloop.RunStep{
		SessionID: "s1", RunID: "run_lost", StepType: "user", Content: `{}`, ToolArgs: json.RawMessage(`{"kind":"program"}`),
	}); err != nil {
		t.Fatal(err)
	}
	res, err := r.step(t, agentloop.StepRequest{})
	if err == nil || !strings.Contains(err.Error(), "lost its script") || res.Outcome != agentloop.OutcomeFailed {
		t.Fatalf("%+v %v", res, err)
	}
	all := r.steps.All("s1")
	if last := all[len(all)-1]; last.StepType != "error" || !strings.Contains(last.Content, "lost its script") {
		t.Errorf("last step %+v", last)
	}
}

func TestProgram_SkipsHistoryCompaction(t *testing.T) {
	r, _ := programRig(t)
	r.cfg.Compactor = failCompactor{t}
	ctx := context.Background()
	for _, s := range []agentloop.RunStep{
		{StepType: "user", Content: "earlier"}, {StepType: "response", Content: "reply"},
	} {
		s.SessionID, s.RunID = "s1", "run_old"
		if _, err := r.steps.Append(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if res, err := startProgram(t, r, `answer("x")`); err != nil || res.Outcome != agentloop.OutcomeAnswered {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestProgram_ScriptNeedsAMessage(t *testing.T) {
	r, _ := programRig(t)
	if _, err := r.step(t, agentloop.StepRequest{Script: `answer("x")`}); err == nil {
		t.Fatal("a Script without a Message was accepted")
	}
	if n := len(r.steps.All("s1")); n != 0 {
		t.Errorf("wrote %d steps", n)
	}
}

// failing makes one Append of a step type fail, once, the way a store that
// hiccups does.
type failing struct {
	*agentloopmem.StepStore
	stepType string
	left     int
}

func (f *failing) Append(ctx context.Context, s agentloop.RunStep) (int64, error) {
	if s.StepType == f.stepType && f.left > 0 {
		f.left--
		return 0, errors.New("store hiccup")
	}
	return f.StepStore.Append(ctx, s)
}

// The retry of a Step whose terminal step did not get stored runs the script
// again; every call before that must still come from the cache or its side
// effect happens twice.
func TestProgram_FailedTerminalWriteKeepsTheCallCacheForTheRetry(t *testing.T) {
	for name, tc := range map[string]struct{ script, terminal string }{
		"response": {`readThing(); answer("x")`, "response"},
		"error":    {`readThing(); throw new Error("boom")`, "error"},
	} {
		tc := tc
		t.Run(name, func(t *testing.T) {
			r, w := programRig(t)
			store := &failing{StepStore: r.steps, stepType: tc.terminal, left: 1}
			r.cfg.Steps = store
			res, err := startProgram(t, r, tc.script)
			if err == nil || res.Outcome != agentloop.OutcomeContinue {
				t.Fatalf("first step: %+v %v, want an infrastructure error", res, err)
			}
			res, _ = r.step(t, agentloop.StepRequest{})
			if res.Outcome != agentloop.OutcomeAnswered && res.Outcome != agentloop.OutcomeFailed {
				t.Fatalf("retry: %+v", res)
			}
			if n := w.count("readThing"); n != 1 {
				t.Errorf("readThing ran %d times over the retry, want 1", n)
			}
		})
	}
}

// One call index can wait twice: for a person, then for an event. The
// delivery must not erase the approval, or the gate asks again.
func TestProgram_ApprovalThenEventAtOneCallAsksOnce(t *testing.T) {
	r, _ := programRig(t)
	r.cfg.Policy = needsApproval()
	res, err := startProgram(t, r, `answer(JSON.stringify(gatedWait()))`)
	if err != nil || res.Suspend == nil || res.Suspend.Reason != sandbox.SuspendApproval {
		t.Fatalf("%+v %v", res, err)
	}
	res, err = r.step(t, agentloop.StepRequest{Resume: &agentloop.Resume{Call: res.Suspend.Call, Kind: agentloop.ResumeGranted}})
	if err != nil || res.Suspend == nil || res.Suspend.Reason != sandbox.SuspendEvent {
		t.Fatalf("after the approval: %+v %v", res, err)
	}
	done, err := r.step(t, agentloop.StepRequest{Resume: &agentloop.Resume{Call: res.Suspend.Call, Kind: agentloop.ResumeDelivered, Value: json.RawMessage(`{"ok":1}`)}})
	if err != nil || done.Outcome != agentloop.OutcomeAnswered || done.FinalText != `{"ok":1}` {
		t.Fatalf("after the delivery: %+v %v", done, err)
	}
	approvals := 0
	for _, s := range r.steps.All("s1") {
		if s.StepType == "suspend" && strings.Contains(s.Content, "approval") {
			approvals++
		}
	}
	if approvals != 1 {
		t.Errorf("approval was requested %d times, want 1", approvals)
	}
}

// A failure after the user step but before the script step is stored is the
// documented retryable case: the retry must run the program, not fail it.
func TestProgram_ScriptStepFailureIsRetryable(t *testing.T) {
	r, _ := programRig(t)
	r.cfg.Steps = &failing{StepStore: r.steps, stepType: "execute_js", left: 1}
	res, err := startProgram(t, r, `answer("x")`)
	if err == nil || res.Outcome != agentloop.OutcomeContinue {
		t.Fatalf("first step: %+v %v", res, err)
	}
	res, err = r.step(t, agentloop.StepRequest{})
	if err != nil || res.Outcome != agentloop.OutcomeAnswered || res.FinalText != "x" {
		t.Fatalf("retry: %+v %v", res, err)
	}
}

type buildsBadlyOnce struct {
	agentloop.SandboxBuilder
	left int
}

func (b *buildsBadlyOnce) Build(ctx context.Context, s agentloop.Session, sc agentloop.Scope, on sandbox.OnEvent) (*sandbox.Sandbox, func(), error) {
	if b.left > 0 {
		b.left--
		return nil, func() {}, errors.New("no sandbox")
	}
	return b.SandboxBuilder.Build(ctx, s, sc, on)
}

func TestProgram_SandboxBuildFailureLeavesNothingBehindAndRetriesWithTheMessage(t *testing.T) {
	r, w := programRig(t)
	r.cfg.SandboxBuilder = &buildsBadlyOnce{SandboxBuilder: eventBuilder{w}, left: 1}
	if _, err := startProgram(t, r, `answer("x")`); err == nil {
		t.Fatal("expected the build error")
	}
	if n := len(r.steps.All("s1")); n != 0 {
		t.Errorf("a failed build left %d steps behind", n)
	}
	if res, err := startProgram(t, r, `answer("x")`); err != nil || res.FinalText != "x" {
		t.Fatalf("retry: %+v %v", res, err)
	}
}

// A program is one iteration however often it waits, so its own steps can
// outgrow the window Step loads; the run's start must still be found.
func TestProgram_ManyWaitsOutgrowTheStepWindow(t *testing.T) {
	r, _ := programRig(t)
	r.cfg.MaxIterations, r.cfg.HistoryWindow = 2, 4
	const waits = 150
	res, err := startProgram(t, r, `let s = 0; for (let i = 0; i < 150; i++) { s += waitEvent().n } answer(String(s))`)
	for i := 0; i < waits; i++ {
		if err != nil || res.Outcome != agentloop.OutcomeSuspended {
			t.Fatalf("wait %d: %+v %v", i, res, err)
		}
		res, err = r.step(t, agentloop.StepRequest{Resume: &agentloop.Resume{Call: res.Suspend.Call, Kind: agentloop.ResumeDelivered, Value: json.RawMessage(`{"n":1}`)}})
	}
	if err != nil || res.Outcome != agentloop.OutcomeAnswered || res.FinalText != "150" {
		t.Fatalf("end: %+v %v", res, err)
	}
}

// callSiteBuilder hands the sandbox's own events to the test, which is where
// a call's position is reported.
type callSiteBuilder struct {
	eventBuilder
	got *[]sandbox.Event
}

func (b callSiteBuilder) Build(ctx context.Context, s agentloop.Session, sc agentloop.Scope, onEvent sandbox.OnEvent) (*sandbox.Sandbox, func(), error) {
	return b.eventBuilder.Build(ctx, s, sc, func(e sandbox.Event) {
		*b.got = append(*b.got, e)
		if onEvent != nil {
			onEvent(e)
		}
	})
}

// A program run's call positions are relative to the stored script, not to
// whatever the sandbox wraps around it.
func TestProgram_CallSitesAreRelativeToTheScript(t *testing.T) {
	r, w := programRig(t)
	var evs []sandbox.Event
	r.cfg.SandboxBuilder = callSiteBuilder{eventBuilder{w}, &evs}
	if _, err := startProgram(t, r, "const a = 1;\n  const t = readThing();\nanswer('x')"); err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if e.Kind == sandbox.EventCall && e.Payload["name"] == "readThing" {
			if e.Payload["line"] != 2 || e.Payload["col"] != 22 {
				t.Errorf("line/col = %v/%v, want 2/22", e.Payload["line"], e.Payload["col"])
			}
			return
		}
	}
	t.Fatal("no readThing call event")
}

// A host that wants to know whether a different script would reach the same
// wait (a migration's dry run) replays the run's steps without the open
// suspend step and with another script in the stored one. That works only
// because the loop reads what to run from the log: a script step with no
// suspension after it is a script to run, from the top, with the calls before
// the wait answered from the cache.
func TestProgram_WithoutItsSuspendStepTheStoredScriptRunsAgain(t *testing.T) {
	r, w := programRig(t)
	res, err := startProgram(t, r, `const a = readThing(); const v = waitEvent(); answer(JSON.stringify([a.n, v]))`)
	if err != nil || res.Outcome != agentloop.OutcomeSuspended {
		t.Fatalf("%+v %v", res, err)
	}
	all := r.steps.All("s1")

	// The copy: same steps, same Seqs, the open suspend step gone, and the
	// script step carrying a script that makes one more call after the wait.
	copied := agentloopmem.NewStepStore()
	for _, s := range all {
		switch s.StepType {
		case agentloop.StepTypeSuspend:
			continue
		case "execute_js":
			s.Content = `const a = readThing(); const v = waitEvent(); readThing(); answer("x")`
		}
		s.Seq = 0 // the memory store numbers its own; only the order is kept here
		if _, err := copied.Append(context.Background(), s); err != nil {
			t.Fatal(err)
		}
	}
	rr := &stepRig{sessions: r.sessions, steps: copied, cfg: r.cfg}
	rr.cfg.Steps = copied
	again, err := rr.step(t, agentloop.StepRequest{})
	if err != nil || again.Outcome != agentloop.OutcomeSuspended || again.Suspend == nil || again.Suspend.Call.Name != "waitEvent" {
		t.Fatalf("the copy did not stop at the same wait: %+v %v", again, err)
	}
	if w.count("readThing") != 1 {
		t.Errorf("readThing ran %d times, want 1: the call before the wait is answered from the cache", w.count("readThing"))
	}
}
