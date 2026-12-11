package agentloop_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentloopmem"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/redact"
)

type stepRig struct {
	sessions *agentloopmem.SessionStore
	steps    *agentloopmem.StepStore
	fake     *fakeLLM
	cfg      agentloop.Config
}

func newStepRig(replies ...llm.CompletionResponse) *stepRig {
	r := &stepRig{
		sessions: agentloopmem.NewSessionStore(nil),
		steps:    agentloopmem.NewStepStore(),
		fake:     newFakeLLM("fake", replies...),
	}
	r.cfg = agentloop.Config{LLM: r.fake, Sessions: r.sessions, Steps: r.steps, SandboxBuilder: emptyBuilder{}, Model: "golden"}
	return r
}

// loop is a fresh Loop every time: nothing a Step relies on may live in
// the process that ran the one before it.
func (r *stepRig) loop() agentloop.Loop { return agentloop.New(r.cfg) }

func (r *stepRig) step(t *testing.T, req agentloop.StepRequest) (agentloop.StepResult, error) {
	t.Helper()
	req.SessionID = "s1"
	return r.loop().Step(context.Background(), req)
}

func TestStep_MessageThinksAndWritesUserAndScriptUnderOneRunID(t *testing.T) {
	r := newStepRig(jsReply("state.n = 1; log('hi');"))
	res, err := r.step(t, agentloop.StepRequest{Message: "go"})
	if err != nil {
		t.Fatalf("step: %v", err)
	}
	if res.Phase != agentloop.PhaseThink || res.Outcome != agentloop.OutcomeContinue || res.RunID == "" {
		t.Fatalf("got %+v", res)
	}
	all := r.steps.All("s1")
	if got := stepTypes(all); !reflect.DeepEqual(got, []string{"user", "execute_js"}) {
		t.Fatalf("types %v", got)
	}
	if all[0].RunID != res.RunID || all[1].RunID != res.RunID {
		t.Errorf("RunIDs %q %q, want %q on both", all[0].RunID, all[1].RunID, res.RunID)
	}
	if len(res.Steps) != 2 || res.Steps[1].Seq == 0 {
		t.Errorf("res.Steps = %+v, want both steps with Seq filled", res.Steps)
	}
}

func TestStep_NextStepActsOnTheStoredScriptWithoutAskingTheModel(t *testing.T) {
	r := newStepRig(jsReply("state.n = 41 + 1; log('n', state.n);"))
	first, err := r.step(t, agentloop.StepRequest{Message: "go"})
	if err != nil {
		t.Fatal(err)
	}
	calls := len(r.fake.Calls())

	res, err := r.step(t, agentloop.StepRequest{})
	if err != nil {
		t.Fatalf("act: %v", err)
	}
	if res.Phase != agentloop.PhaseAct || res.Outcome != agentloop.OutcomeContinue || res.RunID != first.RunID {
		t.Fatalf("got %+v", res)
	}
	if n := len(r.fake.Calls()); n != calls {
		t.Errorf("Act called the model (%d calls, was %d)", n, calls)
	}
	if got := stepTypes(r.steps.All("s1")); !reflect.DeepEqual(got, []string{"user", "execute_js", "execute_js_result"}) {
		t.Errorf("types %v", got)
	}
	if !strings.Contains(string(res.State), `"n":42`) {
		t.Errorf("State = %s, want n=42", res.State)
	}
	// What the script kept must be there for a Step in another process.
	if snap := string(r.sessions.Snapshot("s1")); !strings.Contains(snap, `"n":42`) {
		t.Errorf("snapshot = %s", snap)
	}
}

// The same scenarios the golden file pins for Run, driven one phase per
// Step with a brand new Loop each time, must put byte-identical requests in
// front of the model.
func TestStep_ResumedRunMatchesRunPrompts(t *testing.T) {
	for _, sc := range goldenScenarios() {
		t.Run(sc.name, func(t *testing.T) {
			want := runGoldenScenario(t, sc)

			sessions := agentloopmem.NewSessionStore(nil)
			steps := agentloopmem.NewStepStore()
			cfg := func(fake *fakeLLM) agentloop.Config {
				c := agentloop.Config{LLM: fake, Sessions: sessions, Steps: steps, SandboxBuilder: emptyBuilder{}, Model: "golden"}
				sc.cfg(&c)
				return c
			}
			if _, err := agentloop.New(cfg(newFakeLLM("seed", sc.seed...))).Run(context.Background(), agentloop.RunRequest{SessionID: "s", Message: "seed task"}); err != nil {
				t.Fatal(err)
			}
			fake := newFakeLLM("golden", sc.replies...)
			// One Config, many Loops: AnswerCheck's own counter has to span them.
			c := cfg(fake)
			msg := sc.message
			var last agentloop.StepResult
			for i := 0; i < 100; i++ {
				var err error
				last, err = agentloop.New(c).Step(context.Background(), agentloop.StepRequest{SessionID: "s", Message: msg})
				if err != nil {
					t.Fatalf("step %d: %v", i, err)
				}
				msg = ""
				if last.Outcome != agentloop.OutcomeContinue {
					break
				}
			}
			if last.Outcome != agentloop.OutcomeAnswered || last.Status != "completed" {
				t.Fatalf("final step %+v", last)
			}
			got := recordCalls(fake.Calls())
			if !reflect.DeepEqual(got, want) {
				for i := range want {
					if i >= len(got) || !reflect.DeepEqual(got[i], want[i]) {
						t.Fatalf("request %d differs between Run and resumed Steps:\nrun:  %+v\nstep: %+v", i, want[i], safeIdx(got, i))
					}
				}
				t.Fatalf("Steps made %d requests, Run made %d", len(got), len(want))
			}
		})
	}
}

func TestStep_ClosedRunHasNothingToContinue(t *testing.T) {
	r := newStepRig(llm.CompletionResponse{Content: "DONE\nfine"})
	res, err := r.step(t, agentloop.StepRequest{Message: "go"})
	if err != nil || res.Outcome != agentloop.OutcomeAnswered || res.Status != "completed" || res.FinalText != "fine" {
		t.Fatalf("got %+v, %v", res, err)
	}
	if _, err := r.step(t, agentloop.StepRequest{}); !errors.Is(err, agentloop.ErrNoOpenRun) {
		t.Errorf("err = %v, want ErrNoOpenRun", err)
	}
	empty := newStepRig()
	if _, err := empty.step(t, agentloop.StepRequest{}); !errors.Is(err, agentloop.ErrNoOpenRun) {
		t.Errorf("empty session: err = %v, want ErrNoOpenRun", err)
	}
}

// A new message supersedes an open run. The abandoned script must never
// run afterwards: it answered a question nobody is asking any more.
func TestStep_NewMessageStartsANewRunAndTheOldScriptNeverRuns(t *testing.T) {
	r := newStepRig(
		jsReply("state.old = true;"),
		jsReply("state.fresh = true;"),
	)
	first, err := r.step(t, agentloop.StepRequest{Message: "one"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.step(t, agentloop.StepRequest{Message: "two"})
	if err != nil {
		t.Fatal(err)
	}
	if second.RunID == first.RunID {
		t.Fatal("same RunID for two messages")
	}
	res, err := r.step(t, agentloop.StepRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if res.RunID != second.RunID || res.Phase != agentloop.PhaseAct {
		t.Fatalf("got %+v", res)
	}
	if snap := string(r.sessions.Snapshot("s1")); strings.Contains(snap, "old") || !strings.Contains(snap, "fresh") {
		t.Errorf("snapshot %s: the abandoned run's script ran, or the new one did not", snap)
	}
}

func TestStep_AppendFailureIsATransientError(t *testing.T) {
	steps := newMemorySteps()
	steps.appendErr = errors.New("disk full")
	cfg := agentloop.Config{
		LLM: newFakeLLM("fake", jsReply("log(1)")), Sessions: newMemorySessions(), Steps: steps, SandboxBuilder: emptyBuilder{},
	}
	res, err := agentloop.New(cfg).Step(context.Background(), agentloop.StepRequest{SessionID: "s1", Message: "go"})
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("err = %v, want the store's error", err)
	}
	if res.Outcome != agentloop.OutcomeContinue {
		t.Errorf("Outcome = %v, want Continue: the failure is the store's, not the run's", res.Outcome)
	}
}

func stepTypes(steps []agentloop.RunStep) []string {
	out := make([]string, 0, len(steps))
	for _, s := range steps {
		out = append(out, s.StepType)
	}
	return out
}

func safeIdx(g []goldenCall, i int) any {
	if i < len(g) {
		return g[i]
	}
	return "(missing)"
}

// A correction exists for the run that needed it. Replayed into the next
// run it would be advice about a mistake that run never made, and every
// session stored before corrections existed would prompt differently from
// one stored after.
func TestRun_CorrectionsAreNotReplayedIntoALaterRun(t *testing.T) {
	r := newStepRig(
		llm.CompletionResponse{Content: "I would look at the files."},
		jsReply("answer('first');"),
		jsReply("answer('second');"),
	)
	r.cfg.RequireScript = true
	for _, msg := range []string{"one", "two"} {
		if _, err := r.loop().Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: msg}); err != nil {
			t.Fatal(err)
		}
	}
	calls := r.fake.Calls()
	if len(calls) != 3 {
		t.Fatalf("%d model calls, want 3", len(calls))
	}
	var correction int
	for _, s := range r.steps.All("s1") {
		if s.StepType == agentloop.StepTypeCorrection {
			correction++
		}
	}
	if correction != 1 {
		t.Fatalf("%d correction steps stored, want 1", correction)
	}
	for _, m := range calls[2].Messages {
		if strings.Contains(m.Content, "contained no ```javascript block") || strings.Contains(m.Content, "I would look at the files") {
			t.Errorf("the second run's prompt carries the first run's correction: %q", m.Content)
		}
	}
}

// With a Redactor the stored script is the redacted one, and it is what
// runs and what the model sees next: a secret typed into a reply must not
// reach the model again through the history.
func TestRun_RedactedReplyIsWhatTheModelSeesAgain(t *testing.T) {
	const secret = "s3cr3t-value-123"
	r := newStepRig(
		jsReply("log('"+secret+"'); state.x = 1;"),
		llm.CompletionResponse{Content: "DONE\nok"},
	)
	r.cfg.Redactor = redact.FromSecrets(map[string]string{"api_key": secret})
	if _, err := r.loop().Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "go"}); err != nil {
		t.Fatal(err)
	}
	for _, m := range r.fake.Calls()[1].Messages {
		if strings.Contains(m.Content, secret) {
			t.Errorf("secret reached the model on the second turn: %q", m.Content)
		}
	}
}
