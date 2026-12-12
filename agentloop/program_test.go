package agentloop_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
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
	sb.Func(sandbox.FuncSpec{Name: "waitEvent", Class: sandbox.Read, Handler: func(c sandbox.Call) (any, error) {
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
