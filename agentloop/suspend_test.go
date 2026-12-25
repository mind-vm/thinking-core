package agentloop_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentloopmem"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/redact"
	"github.com/mind-vm/thinking-core/sandbox"
)

// world counts what the scripts' side effects did, across every sandbox the
// builder makes: a suspended script runs again in a new sandbox, and "the
// handler ran once in total" is the property under test.
type world struct {
	mu sync.Mutex
	n  map[string]int
}

func newWorld() *world { return &world{n: map[string]int{}} }

func (w *world) hit(name string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.n[name]++
	return w.n[name]
}

func (w *world) count(name string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.n[name]
}

type suspendBuilder struct{ w *world }

func (b suspendBuilder) Build(_ context.Context, _ agentloop.Session, _ agentloop.Scope, onEvent sandbox.OnEvent) (*sandbox.Sandbox, func(), error) {
	sb := sandbox.New(sandbox.SleepPack(), sandbox.InputPack(sandbox.SuspendForInput()))
	if onEvent != nil {
		sb.SetOnEvent(onEvent)
	}
	sb.SetGate(sandbox.GateConfig{Approvals: sandbox.SuspendingApprovals()})
	for name, class := range map[string]sandbox.Class{"readThing": sandbox.Read, "danger": sandbox.Write, "irrev": sandbox.Irreversible} {
		name := name
		sb.Func(sandbox.FuncSpec{Name: name, Class: class, Handler: func(sandbox.Call) (any, error) {
			return map[string]any{"n": b.w.hit(name)}, nil
		}})
	}
	return sb, func() {}, nil
}

// needsApproval asks for every Write and lets the rest through.
func needsApproval() sandbox.Policy {
	return sandbox.PolicyFunc(func(_ context.Context, c sandbox.Call) sandbox.Decision {
		if c.Class == sandbox.Write {
			return sandbox.Approve("needs approval")
		}
		return sandbox.Allow()
	})
}

func suspendRig(w *world, replies ...string) *stepRig {
	var resps []llm.CompletionResponse
	for _, code := range replies {
		resps = append(resps, jsReply(code))
	}
	r := newStepRig(resps...)
	r.cfg.SandboxBuilder = suspendBuilder{w}
	r.cfg.Policy = needsApproval()
	// One cache across the per-call Loops: Step's callers share it the way
	// they share the stores, or a re-run cannot be answered from it.
	r.cfg.CallCache = sandbox.NewMemoryCallCache()
	return r
}

// suspendedAt runs a script until it suspends and returns the suspension.
func suspendedAt(t *testing.T, r *stepRig, msg string) agentloop.StepResult {
	t.Helper()
	if _, err := r.step(t, agentloop.StepRequest{Message: msg}); err != nil {
		t.Fatal(err)
	}
	res, err := r.step(t, agentloop.StepRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != agentloop.OutcomeSuspended || res.Suspend == nil || res.Status != "suspended" {
		t.Fatalf("got %+v, want a suspended Act", res)
	}
	return res
}

func TestStep_SleepSuspendsThenResumeReplaysFromTheCache(t *testing.T) {
	w := newWorld()
	r := suspendRig(w, `state.v = readThing(); sleep(60000); answer("x")`)
	res := suspendedAt(t, r, "go")
	if res.Phase != agentloop.PhaseAct || res.Suspend.Reason != sandbox.SuspendSleep || res.State != nil {
		t.Errorf("result %+v", res)
	}
	runID := res.RunID
	want := []string{"user", "execute_js", "suspend"}
	if got := stepTypes(r.steps.All("s1")); !reflect.DeepEqual(got, want) {
		t.Fatalf("types %v, want %v", got, want)
	}
	if snap := string(r.sessions.Snapshot("s1")); strings.Contains(snap, `"v"`) {
		t.Errorf("a suspended script persisted state: %s", snap)
	}

	// Asking again changes nothing and builds nothing.
	again, err := r.step(t, agentloop.StepRequest{})
	if !errors.Is(err, agentloop.ErrRunSuspended) || again.Outcome != agentloop.OutcomeSuspended || again.Suspend == nil || again.RunID != runID {
		t.Fatalf("second Step: %+v, %v", again, err)
	}
	if got := stepTypes(r.steps.All("s1")); !reflect.DeepEqual(got, want) {
		t.Errorf("a Step on a suspended run wrote steps: %v", got)
	}

	done, err := r.step(t, agentloop.StepRequest{Resume: &agentloop.Resume{Call: res.Suspend.Call, Kind: agentloop.ResumeWoke}})
	if err != nil {
		t.Fatal(err)
	}
	if done.Outcome != agentloop.OutcomeAnswered || done.RunID != runID || done.FinalText != "x" {
		t.Fatalf("resumed: %+v", done)
	}
	if got := stepTypes(r.steps.All("s1")); !reflect.DeepEqual(got, []string{"user", "execute_js", "suspend", "resume", "execute_js_result", "response"}) {
		t.Errorf("types %v", got)
	}
	if w.count("readThing") != 1 {
		t.Errorf("readThing ran %d times over the suspension, want 1", w.count("readThing"))
	}
}

// The cache holds a script's records only while it can still be re-run.
func TestStep_CacheIsForgottenOnceTheResultIsStored(t *testing.T) {
	w := newWorld()
	r := suspendRig(w, `readThing(); sleep(60000); answer("x")`)
	res := suspendedAt(t, r, "go")
	key := sandbox.CallKey{Session: "s1", Seq: res.Suspend.Call.Seq, Index: 0}
	if _, ok, _ := r.cfg.CallCache.Get(context.Background(), key); !ok {
		t.Fatal("no record while suspended")
	}
	if _, err := r.step(t, agentloop.StepRequest{Resume: &agentloop.Resume{Call: res.Suspend.Call, Kind: agentloop.ResumeWoke}}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := r.cfg.CallCache.Get(context.Background(), key); ok {
		t.Error("record kept after the result was written")
	}
}

func TestStep_ApprovalGrantedRunsTheCallOnce(t *testing.T) {
	w := newWorld()
	r := suspendRig(w, `readThing(); danger(); answer("done")`)
	res := suspendedAt(t, r, "go")
	if res.Suspend.Reason != sandbox.SuspendApproval || res.Suspend.Call.Name != "danger" || res.Suspend.Call.Index != 1 {
		t.Fatalf("suspension %+v", res.Suspend)
	}
	if w.count("danger") != 0 {
		t.Fatal("ran before approval")
	}
	done, err := r.step(t, agentloop.StepRequest{Resume: &agentloop.Resume{Call: res.Suspend.Call, Kind: agentloop.ResumeGranted}})
	if err != nil || done.Outcome != agentloop.OutcomeAnswered {
		t.Fatalf("%+v %v", done, err)
	}
	if w.count("danger") != 1 || w.count("readThing") != 1 {
		t.Errorf("danger %d readThing %d, want 1 and 1", w.count("danger"), w.count("readThing"))
	}
}

func TestStep_ApprovalDeniedIsCaughtByTheScriptAndThenTheModelThinks(t *testing.T) {
	w := newWorld()
	r := suspendRig(w, `try { danger() } catch (e) { log("caught: " + e.message) }`, `answer("fine")`)
	res := suspendedAt(t, r, "go")
	acted, err := r.step(t, agentloop.StepRequest{Resume: &agentloop.Resume{Call: res.Suspend.Call, Kind: agentloop.ResumeDenied, Reason: "not on a Friday"}})
	if err != nil || acted.Outcome != agentloop.OutcomeContinue {
		t.Fatalf("%+v %v", acted, err)
	}
	result := r.steps.All("s1")[len(r.steps.All("s1"))-1]
	if result.StepType != "execute_js_result" || !strings.Contains(result.Content, "caught:") || !strings.Contains(result.Content, "not on a Friday") {
		t.Errorf("result step %q: %q", result.StepType, result.Content)
	}
	if w.count("danger") != 0 {
		t.Error("a denied call ran")
	}
	next, err := r.step(t, agentloop.StepRequest{})
	if err != nil || next.Phase != agentloop.PhaseThink {
		t.Fatalf("next phase %+v %v", next, err)
	}
}

func TestStep_ResumeMustMatchTheSuspension(t *testing.T) {
	w := newWorld()
	r := suspendRig(w, `danger(); answer("x")`)
	res := suspendedAt(t, r, "go")
	n := len(r.steps.All("s1"))
	good := res.Suspend.Call
	cases := map[string]agentloop.Resume{
		"other index": {Call: sandbox.CallRef{Seq: good.Seq, Index: good.Index + 1}, Kind: agentloop.ResumeGranted},
		"other seq":   {Call: sandbox.CallRef{Seq: good.Seq + 5, Index: good.Index}, Kind: agentloop.ResumeGranted},
		"wrong kind":  {Call: good, Kind: agentloop.ResumeWoke},
		"answered":    {Call: good, Kind: agentloop.ResumeAnswered},
	}
	for name, rs := range cases {
		rs := rs
		if _, err := r.step(t, agentloop.StepRequest{Resume: &rs}); !errors.Is(err, agentloop.ErrNotSuspended) {
			t.Errorf("%s: err = %v, want ErrNotSuspended", name, err)
		}
	}
	if len(r.steps.All("s1")) != n {
		t.Error("a rejected resume wrote a step")
	}
	// The name is not part of the match: a handler that authorizes on behalf
	// of another function suspends under that function's name.
	other := agentloop.Resume{Call: sandbox.CallRef{Seq: good.Seq, Index: good.Index, Name: "somethingElse"}, Kind: agentloop.ResumeGranted}
	if done, err := r.step(t, agentloop.StepRequest{Resume: &other}); err != nil || done.Outcome != agentloop.OutcomeAnswered {
		t.Errorf("a resume with another name: %+v %v", done, err)
	}
}

func TestStep_ResumeNeedsASuspendedOpenRun(t *testing.T) {
	r := suspendRig(newWorld(), `log(1)`)
	rs := &agentloop.Resume{Kind: agentloop.ResumeWoke}
	if _, err := r.step(t, agentloop.StepRequest{Resume: rs}); !errors.Is(err, agentloop.ErrNoOpenRun) {
		t.Errorf("no run: %v", err)
	}
	if _, err := r.step(t, agentloop.StepRequest{Message: "go"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.step(t, agentloop.StepRequest{Resume: rs}); !errors.Is(err, agentloop.ErrNotSuspended) {
		t.Errorf("run not suspended: %v", err)
	}
	if _, err := r.step(t, agentloop.StepRequest{Message: "x", Resume: rs}); err == nil || errors.Is(err, agentloop.ErrNotSuspended) {
		t.Errorf("Message with Resume: %v, want a plain refusal", err)
	}
}

func TestStep_AskAnsweredReturnsTheValue(t *testing.T) {
	w := newWorld()
	r := suspendRig(w, `answer(String(ask({type:"confirm", message:"sure?"})))`)
	res := suspendedAt(t, r, "go")
	if res.Suspend.Reason != sandbox.SuspendInput {
		t.Fatalf("suspension %+v", res.Suspend)
	}
	done, err := r.step(t, agentloop.StepRequest{Resume: &agentloop.Resume{Call: res.Suspend.Call, Kind: agentloop.ResumeAnswered, Value: json.RawMessage(`true`)}})
	if err != nil || done.FinalText != "true" {
		t.Fatalf("%+v %v", done, err)
	}
}

// A new process has no cache: the earlier calls run again. That is the price
// of a cache that is not persisted, and a host that cannot pay it supplies a
// durable sandbox.CallCache.
func TestStep_FreshCacheAfterACrashRunsEarlierCallsAgain(t *testing.T) {
	w := newWorld()
	r := suspendRig(w, `readThing(); sleep(60000); answer("x")`)
	res := suspendedAt(t, r, "go")
	r.cfg.CallCache = nil // a new process: New makes an empty memory cache
	done, err := r.step(t, agentloop.StepRequest{Resume: &agentloop.Resume{Call: res.Suspend.Call, Kind: agentloop.ResumeWoke}})
	if err != nil || done.Outcome != agentloop.OutcomeAnswered || done.RunID != res.RunID {
		t.Fatalf("%+v %v", done, err)
	}
	if w.count("readThing") != 2 {
		t.Errorf("readThing ran %d times, want 2 (once before, once again)", w.count("readThing"))
	}
}

// A new Message on a suspended run abandons the suspension: it says so, and
// the old call can no longer be resumed.
func TestStep_MessageAbandonsASuspendedRunWithAWarning(t *testing.T) {
	w := newWorld()
	r := suspendRig(w, `danger(); answer("x")`, `log("new run")`)
	res := suspendedAt(t, r, "go")
	var events []agentloop.RunEvent
	next, err := r.step(t, agentloop.StepRequest{Message: "never mind", OnEvent: func(e agentloop.RunEvent) { events = append(events, e) }})
	if err != nil {
		t.Fatal(err)
	}
	if next.RunID == res.RunID {
		t.Error("a Message continued the suspended run")
	}
	if !eventWithContent(events, "warning", "suspended") {
		t.Errorf("no warning about the abandoned suspension: %+v", events)
	}
	if _, err := r.step(t, agentloop.StepRequest{Resume: &agentloop.Resume{Call: res.Suspend.Call, Kind: agentloop.ResumeGranted}}); !errors.Is(err, agentloop.ErrNotSuspended) {
		t.Errorf("resuming the abandoned run: %v, want ErrNotSuspended", err)
	}
	if w.count("danger") != 0 {
		t.Error("the abandoned call ran")
	}
}

func runRig(w *world, resolver agentloop.Resolver) agentloop.Config {
	return agentloop.Config{
		LLM:            nil,
		Sessions:       agentloopmem.NewSessionStore(nil),
		Steps:          agentloopmem.NewStepStore(),
		SandboxBuilder: suspendBuilder{w},
		Policy:         needsApproval(),
		Resolver:       resolver,
		Model:          "golden",
	}
}

func TestRun_ResolverCompletesTheRunInOneCall(t *testing.T) {
	w := newWorld()
	cfg := runRig(w, func(_ context.Context, s sandbox.Suspension) (agentloop.Resume, error) {
		switch s.Reason {
		case sandbox.SuspendSleep:
			return agentloop.Resume{Call: s.Call, Kind: agentloop.ResumeWoke}, nil
		case sandbox.SuspendApproval:
			return agentloop.Resume{Call: s.Call, Kind: agentloop.ResumeGranted}, nil
		}
		return agentloop.Resume{}, agentloop.ErrUnresolved
	})
	cfg.LLM = newFakeLLM("fake", jsReply(`irrev(); sleep(60000); danger(); answer("done")`))
	res, err := agentloop.New(cfg).Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "go"})
	if err != nil || res.Status != "completed" || res.FinalText != "done" {
		t.Fatalf("%+v %v", res, err)
	}
	if w.count("irrev") != 1 || w.count("danger") != 1 {
		t.Errorf("irrev %d danger %d, want 1 and 1: a re-run repeated a side effect", w.count("irrev"), w.count("danger"))
	}
	var types []string
	for _, s := range cfg.Steps.(*agentloopmem.StepStore).All("s1") {
		types = append(types, s.StepType)
	}
	if strings.Count(strings.Join(types, ","), "suspend") != 2 || strings.Count(strings.Join(types, ","), "resume") != 2 {
		t.Errorf("steps %v, want two suspend/resume pairs", types)
	}
}

func TestRun_WithoutAResolverAShortSleepRunsInline(t *testing.T) {
	cfg := runRig(newWorld(), nil)
	cfg.LLM = newFakeLLM("fake", jsReply(`sleep(10); answer("x")`))
	res, err := agentloop.New(cfg).Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "go"})
	if err != nil || res.Status != "completed" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestRun_WithoutAResolverALongSleepIsWaitedOut(t *testing.T) {
	cfg := runRig(newWorld(), nil)
	cfg.LLM = newFakeLLM("fake", jsReply(`sleep(1100); answer("x")`))
	start := time.Now()
	res, err := agentloop.New(cfg).Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "go"})
	if err != nil || res.Status != "completed" {
		t.Fatalf("%+v %v", res, err)
	}
	if time.Since(start) < time.Second {
		t.Errorf("returned after %s: the default resolver did not wait", time.Since(start))
	}
}

func TestRun_WithoutAResolverAnApprovalEndsSuspended(t *testing.T) {
	w := newWorld()
	cfg := runRig(w, nil)
	cfg.LLM = newFakeLLM("fake", jsReply(`danger(); answer("x")`))
	res, err := agentloop.New(cfg).Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "go"})
	if !errors.Is(err, agentloop.ErrRunSuspended) || res.Status != "suspended" || res.Suspend == nil || res.Suspend.Reason != sandbox.SuspendApproval {
		t.Fatalf("%+v %v", res, err)
	}
	if w.count("danger") != 0 {
		t.Error("ran without approval")
	}
}

func TestRun_ResolverFailureEndsTheRunAsAnError(t *testing.T) {
	cfg := runRig(newWorld(), func(context.Context, sandbox.Suspension) (agentloop.Resume, error) {
		return agentloop.Resume{}, errors.New("approver offline")
	})
	cfg.LLM = newFakeLLM("fake", jsReply(`danger()`))
	res, err := agentloop.New(cfg).Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "go"})
	if err == nil || !strings.Contains(err.Error(), "approver offline") || res.Status != "error" {
		t.Fatalf("%+v %v", res, err)
	}
}

// A script whose step the log would not take has no identity to resume, so
// pausing it would run its earlier calls again. It becomes an error the
// model reads, and Run goes on rather than looping on the suspension.
func TestRun_SuspensionWithoutAScriptIdentityIsAScriptError(t *testing.T) {
	w := newWorld()
	cfg := runRig(w, nil)
	cfg.Steps = dropsScripts{agentloopmem.NewStepStore()}
	cfg.LLM = newFakeLLM("fake", jsReply(`readThing(); danger()`), jsReply(`answer("gave up")`))
	res, err := agentloop.New(cfg).Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "go"})
	if err != nil || res.Status != "completed" {
		t.Fatalf("%+v %v", res, err)
	}
	var sawError bool
	for _, c := range cfg.LLM.(*fakeLLM).Calls() {
		for _, m := range c.Messages {
			if strings.Contains(m.Content, "cannot pause here") {
				sawError = true
			}
		}
	}
	if !sawError {
		t.Error("the model was not told why the script stopped")
	}
	if w.count("danger") != 0 {
		t.Error("ran without approval")
	}
}

type dropsScripts struct{ *agentloopmem.StepStore }

func (d dropsScripts) Append(ctx context.Context, s agentloop.RunStep) (int64, error) {
	if s.StepType == "execute_js" {
		return 0, errors.New("disk full")
	}
	return d.StepStore.Append(ctx, s)
}

func TestResolveSleepWaitsUntilTheWakeUpTimeOrTheContextEnds(t *testing.T) {
	susp := func(d time.Duration) sandbox.Suspension {
		p, _ := json.Marshal(sandbox.SleepPayload{Ms: d.Milliseconds(), Until: time.Now().Add(d)})
		return sandbox.Suspension{Reason: sandbox.SuspendSleep, Payload: p, Call: sandbox.CallRef{Seq: 4, Index: 2, Name: "sleep"}}
	}
	s := susp(40 * time.Millisecond)
	start := time.Now()
	r, err := agentloop.ResolveSleep(context.Background(), s)
	if err != nil || r.Kind != agentloop.ResumeWoke || r.Call != s.Call || time.Since(start) < 30*time.Millisecond {
		t.Fatalf("%+v %v after %s", r, err, time.Since(start))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := agentloop.ResolveSleep(ctx, susp(time.Hour)); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("cancelled wait: %v", err)
	}
	if _, err := agentloop.ResolveSleep(context.Background(), sandbox.Suspension{Reason: sandbox.SuspendApproval}); !errors.Is(err, agentloop.ErrUnresolved) {
		t.Errorf("approval: %v, want ErrUnresolved", err)
	}
}

// The log is a durable trace a person may read later: a secret in an
// approval question or an ask() answer must not be in any stored step or
// emitted event, while the resume still finds its suspension.
func TestStep_RedactsSuspendAndResumeSteps(t *testing.T) {
	const secret = "sk-live-0123456789abcdef"
	w := newWorld()
	r := suspendRig(w, `danger("`+secret+`"); answer("x")`)
	r.cfg.Redactor = redact.FromSecrets(map[string]string{"key": secret})
	r.cfg.Policy = sandbox.PolicyFunc(func(_ context.Context, c sandbox.Call) sandbox.Decision {
		if c.Class == sandbox.Write {
			return sandbox.Approve("needs approval for " + secret)
		}
		return sandbox.Allow()
	})
	var events []agentloop.RunEvent
	onEvent := func(e agentloop.RunEvent) { events = append(events, e) }
	if _, err := r.step(t, agentloop.StepRequest{Message: "go", OnEvent: onEvent}); err != nil {
		t.Fatal(err)
	}
	res, err := r.step(t, agentloop.StepRequest{OnEvent: onEvent})
	if err != nil || res.Suspend == nil {
		t.Fatalf("%+v %v", res, err)
	}
	// Resume from what the log holds, as a worker in another process would.
	again, err := r.step(t, agentloop.StepRequest{})
	if !errors.Is(err, agentloop.ErrRunSuspended) {
		t.Fatal(err)
	}
	rs := agentloop.Resume{Call: again.Suspend.Call, Kind: agentloop.ResumeDenied, Reason: "no " + secret}
	if _, err := r.step(t, agentloop.StepRequest{Resume: &rs, OnEvent: onEvent}); err != nil {
		t.Fatalf("resume from redacted log: %v", err)
	}
	var saw bool
	for _, s := range r.steps.All("s1") {
		if s.StepType == agentloop.StepTypeSuspend || s.StepType == agentloop.StepTypeResume {
			saw = true
		}
		if strings.Contains(s.Content, secret) || strings.Contains(string(s.ToolArgs), secret) {
			t.Errorf("%s step holds the secret: %q %s", s.StepType, s.Content, s.ToolArgs)
		}
	}
	if !saw {
		t.Fatal("no suspend/resume steps")
	}
	for _, e := range events {
		b, _ := json.Marshal(e)
		if strings.Contains(string(b), secret) {
			t.Errorf("event %s holds the secret: %s", e.Type, b)
		}
	}
}

// The approval payload now carries the call's arguments, which is where a
// secret most plausibly sits. The stored suspend step must not keep it, yet
// the step must still say there were arguments.
func TestStep_RedactsSecretInApprovalArgs(t *testing.T) {
	const secret = "sk-live-0123456789abcdef"
	w := newWorld()
	r := suspendRig(w, `danger("`+secret+`")`)
	r.cfg.Redactor = redact.FromSecrets(map[string]string{"key": secret})
	r.cfg.Policy = sandbox.PolicyFunc(func(_ context.Context, c sandbox.Call) sandbox.Decision {
		if c.Class == sandbox.Write {
			return sandbox.Approve("needs approval")
		}
		return sandbox.Allow()
	})
	if _, err := r.step(t, agentloop.StepRequest{Message: "go"}); err != nil {
		t.Fatal(err)
	}
	res, err := r.step(t, agentloop.StepRequest{})
	if err != nil || res.Suspend == nil {
		t.Fatalf("%+v %v", res, err)
	}
	var stored int
	for _, s := range r.steps.All("s1") {
		if s.StepType != agentloop.StepTypeSuspend {
			continue
		}
		stored++
		if strings.Contains(string(s.ToolArgs), secret) || strings.Contains(s.Content, secret) {
			t.Errorf("stored suspend step holds the secret: %s", s.ToolArgs)
		}
		if !strings.Contains(string(s.ToolArgs), `"args"`) {
			t.Errorf("stored suspend step dropped the args field: %s", s.ToolArgs)
		}
	}
	if stored == 0 {
		t.Fatal("no suspend step stored")
	}
}

// A secret with a quote or & is escaped in the stored JSON, so a byte match on
// the raw value misses it unless the redactor also knows the escaped forms.
// The script builds the value at run time because the model's own code is
// redacted before it runs, which would hide the bug.
func TestStep_RedactsJSONEscapedSecretInApprovalArgs(t *testing.T) {
	const secret = `p&ss"w`
	w := newWorld()
	r := suspendRig(w, `danger("p&ss" + String.fromCharCode(34) + "w")`)
	r.cfg.Redactor = redact.FromSecrets(map[string]string{"key": secret})
	r.cfg.Policy = sandbox.PolicyFunc(func(_ context.Context, c sandbox.Call) sandbox.Decision {
		if c.Class == sandbox.Write {
			return sandbox.Approve("needs approval")
		}
		return sandbox.Allow()
	})
	if _, err := r.step(t, agentloop.StepRequest{Message: "go"}); err != nil {
		t.Fatal(err)
	}
	res, err := r.step(t, agentloop.StepRequest{})
	if err != nil || res.Suspend == nil {
		t.Fatalf("%+v %v", res, err)
	}
	forms := []string{secret, `p\u0026ss\"w`, `p&ss\"w`}
	var stored int
	for _, s := range r.steps.All("s1") {
		if s.StepType != agentloop.StepTypeSuspend {
			continue
		}
		stored++
		for _, f := range forms {
			if strings.Contains(string(s.ToolArgs), f) || strings.Contains(s.Content, f) {
				t.Errorf("stored suspend step holds %q: %s", f, s.ToolArgs)
			}
		}
	}
	if stored == 0 {
		t.Fatal("no suspend step stored")
	}
}

// An event is answered only by a delivery, and a delivery answers nothing
// else: a child's output must not be able to approve a call or stand in for
// a person's answer.
// A review is answered with a value. A bare yes is the gate's and does not
// pass for one, or a driver that grants everything would release it.
func TestStep_AReviewTakesAnAnswerAndNoYes(t *testing.T) {
	p, _ := programRig(t)
	ev, err := startProgram(t, p, `review()`)
	if err != nil || ev.Suspend == nil || ev.Suspend.Reason != sandbox.SuspendReview {
		t.Fatalf("%+v %v", ev, err)
	}
	for _, k := range []agentloop.ResumeKind{agentloop.ResumeGranted, agentloop.ResumeDenied, agentloop.ResumeDelivered, agentloop.ResumeWoke} {
		if _, err := p.step(t, agentloop.StepRequest{Resume: &agentloop.Resume{Call: ev.Suspend.Call, Kind: k}}); !errors.Is(err, agentloop.ErrNotSuspended) {
			t.Errorf("%s answered a review: %v", k, err)
		}
	}
	if _, err := p.step(t, agentloop.StepRequest{Resume: &agentloop.Resume{Call: ev.Suspend.Call, Kind: agentloop.ResumeAnswered, Value: json.RawMessage(`{"approved":true}`)}}); err != nil {
		t.Errorf("the answer: %v", err)
	}
}

func TestStep_ResumeKindsMatchTheirReasons(t *testing.T) {
	w := newWorld()
	r := suspendRig(w, `danger(); answer("x")`)
	res := suspendedAt(t, r, "go")
	if _, err := r.step(t, agentloop.StepRequest{Resume: &agentloop.Resume{Call: res.Suspend.Call, Kind: agentloop.ResumeDelivered, Value: json.RawMessage(`1`)}}); !errors.Is(err, agentloop.ErrNotSuspended) {
		t.Errorf("a delivery answered an approval: %v", err)
	}

	in := suspendRig(newWorld(), `ask({type: "text", message: "name?"}); answer("x")`)
	got := suspendedAt(t, in, "go")
	if _, err := in.step(t, agentloop.StepRequest{Resume: &agentloop.Resume{Call: got.Suspend.Call, Kind: agentloop.ResumeDelivered, Value: json.RawMessage(`"x"`)}}); !errors.Is(err, agentloop.ErrNotSuspended) {
		t.Errorf("a delivery answered an input: %v", err)
	}

	p, _ := programRig(t)
	ev, err := startProgram(t, p, `waitEvent()`)
	if err != nil || ev.Suspend == nil {
		t.Fatalf("%+v %v", ev, err)
	}
	for _, k := range []agentloop.ResumeKind{agentloop.ResumeAnswered, agentloop.ResumeGranted, agentloop.ResumeWoke} {
		if _, err := p.step(t, agentloop.StepRequest{Resume: &agentloop.Resume{Call: ev.Suspend.Call, Kind: k}}); !errors.Is(err, agentloop.ErrNotSuspended) {
			t.Errorf("%s answered an event: %v", k, err)
		}
	}
}
