package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

// defineWorkflow publishes a workflow. A workflow makes no model call, so
// every rig here has an empty script for the model: a request to it is a
// failure of the test (the server answers 500 and the instance would not
// complete).
func (r *rig) defineWorkflow(id, code string, packs ...string) Definition {
	r.t.Helper()
	d, err := r.eng.PutDefinition(context.Background(), r.tenant.ID, Definition{ID: id, Kind: KindWorkflow, Code: code, Packs: packs})
	if err != nil {
		r.t.Fatal(err)
	}
	return d
}

func (r *rig) startInstance(def, input string) Agent {
	r.t.Helper()
	a, err := r.eng.Start(context.Background(), r.tenant.ID, StartSpec{Definition: def, Input: json.RawMessage(input)})
	if err != nil {
		r.t.Fatal(err)
	}
	return a
}

func (r *rig) eventTypes(id string, typ string) []map[string]any {
	r.t.Helper()
	rows, err := r.pool.Query(context.Background(),
		`SELECT payload::text FROM events WHERE agent_id = $1 AND type = $2 ORDER BY id`, id, typ)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			r.t.Fatal(err)
		}
		m := map[string]any{}
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

func stageNames(evs []map[string]any) string {
	var names []string
	for _, e := range evs {
		names = append(names, e["name"].(string))
	}
	return strings.Join(names, ",")
}

// An instance runs to completed with what the script returned as its output,
// and the model is never asked: the rig's model has no replies, and a request
// to it would be a 500.
func TestWorkflow_RunsToCompletedWithOutput(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("double", `
stage("start");
const n = input.n * 2;
stage("done");
return { n, wait: ms("2h") };`)
	r.run()
	ag := r.startInstance("double", `{ "n": 21 }`)
	if ag.Kind != KindWorkflow {
		t.Fatalf("kind = %q", ag.Kind)
	}
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if got.Output == nil || *got.Output != `{"n":42,"wait":7200000}` {
		t.Fatalf("output = %v", got.Output)
	}
	if got.Stage != "done" {
		t.Fatalf("stage = %q, want the last one reached", got.Stage)
	}
	if n := len(r.llm.Requests()); n != 0 {
		t.Fatalf("a workflow asked the model %d times", n)
	}
	if got := strings.Join(r.stepTypes(ag.ID), ","); got != "user,execute_js,response" {
		t.Fatalf("steps = %s", got)
	}
	if names := stageNames(r.eventTypes(ag.ID, "stage")); names != "start,done" {
		t.Fatalf("stage events = %s", names)
	}
	// The input is the user step: what the instance was started with is
	// text a person wrote.
	if first := r.steps(ag.ID)[0]; first.StepType != "user" || first.Content != `{"n":21}` {
		t.Fatalf("user step = %q %q", first.StepType, first.Content)
	}
}

func TestWorkflow_ThrowFailsWithReason(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("boom", `throw new Error("the ledger is closed");`)
	r.run()
	ag := r.startInstance("boom", `null`)
	eventually(t, "the instance to fail", wait, func() bool { return r.agent(ag.ID).Status == StatusFailed })
	got := r.agent(ag.ID)
	if !strings.Contains(got.Failure, "the ledger is closed") {
		t.Fatalf("failure = %q, want the script's own message", got.Failure)
	}
	if got.Output != nil {
		t.Fatalf("a failed instance has output %q", *got.Output)
	}
	if got := strings.Join(r.stepTypes(ag.ID), ","); got != "user,execute_js,error" {
		t.Fatalf("steps = %s", got)
	}
}

// agent() passes the static check, which is the diagram's, but
// nothing runs them yet; a script that calls one must fail at once with a
// message that says why and not wait for a child that cannot exist.
func TestWorkflow_NotYetBuiltinsFailClearly(t *testing.T) {
	for _, tc := range []struct{ name, code, want string }{
		{"agent", `return agent("clerk", {});`, "agent() is not available"},
		{"all", `return all([() => agent("clerk", {})]);`, "all() is not available"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, nil)
			r.define("clerk", nil, Limits{})
			d, err := r.eng.PutDefinition(context.Background(), r.tenant.ID,
				Definition{ID: "wf", Kind: KindWorkflow, Code: tc.code, Agents: map[string]int{"clerk": 0}})
			if err != nil {
				t.Fatal(err)
			}
			r.run()
			ag := r.startInstance(d.ID, `null`)
			eventually(t, "the instance to fail", wait, func() bool { return r.agent(ag.ID).Status == StatusFailed })
			if f := r.agent(ag.ID).Failure; !strings.Contains(f, tc.want) {
				t.Fatalf("failure = %q, want it to say %q", f, tc.want)
			}
		})
	}
}

// sleep suspends the script, which then runs again from the top. The calls
// before the wait are replayed from the cache, so a counting handler ran
// once however many times the script did.
func TestWorkflow_SleepResumesFromTheCache(t *testing.T) {
	cp, counter := fakellm.CountingPack("count", sandbox.Write)
	r := newRig(t, func(o *Options) { o.Capabilities = map[string]agentloop.Capability{"count": cp} })
	r.defineWorkflow("sleeper", `
count("a");
stage("before");
sleep(1500);
stage("after");
return input;`, "count")
	r.run()
	ag := r.startInstance("sleeper", `"hello"`)
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if counter.Load() != 1 {
		t.Fatalf("the handler ran %d times across the wait, want 1 (the re-run replays from the cache)", counter.Load())
	}
	if got.Output == nil || *got.Output != `"hello"` {
		t.Fatalf("output = %v: the input must survive a resume", got.Output)
	}
	if names := stageNames(r.eventTypes(ag.ID, "stage")); names != "before,after" {
		t.Fatalf("stage events = %s, want each once", names)
	}
}

// A phase that was dropped (here: fenced by an outsider) leaves no event and
// no cache record, so the retry stages again and the feed still shows each
// stage once. The dropped phase is the second one, the resume after the sleep:
// the calls are keyed by the step that holds the script, which only a resume
// shares with the phase before it. A record that outlived the dropped phase
// would answer the retry from the cache and the stage would never be staged.
func TestWorkflow_StageEventsOnceAcrossARePhase(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("staged", `
stage("one");
sleep(1500);
stage("two");
return 1;`)
	var mu sync.Mutex
	commits := 0
	r.eng.hooks.beforeCommit = func(ctx context.Context, id string) {
		mu.Lock()
		commits++
		n := commits
		mu.Unlock()
		if n == 2 {
			if _, err := r.pool.Exec(ctx, `UPDATE agents SET epoch = epoch + 1, version = version + 1 WHERE id = $1`, id); err != nil {
				t.Error(err)
			}
		}
	}
	r.run()
	ag := r.startInstance("staged", `null`)
	r.waitStatus(ag.ID, StatusCompleted, wait)
	if names := stageNames(r.eventTypes(ag.ID, "stage")); names != "one,two" {
		t.Fatalf("stage events = %q, want one and two once each", names)
	}
	mu.Lock()
	defer mu.Unlock()
	if commits < 3 {
		t.Fatalf("%d commits: the second phase was not dropped and retried, so this proved nothing", commits)
	}
}

func TestWorkflow_ContinueAsNewStartsAFreshRun(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("counter", `
const n = input.n;
stage("round");
if (when("more", n < 3)) { return continueAsNew({ n: n + 1 }); }
return { finished: n };`)
	r.run()
	ag := r.startInstance("counter", `{"n": 1}`)
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if got.Output == nil || *got.Output != `{"finished":3}` {
		t.Fatalf("output = %v", got.Output)
	}
	users := 0
	var inputs []string
	for _, s := range r.steps(ag.ID) {
		if s.StepType == "user" {
			users++
			inputs = append(inputs, s.Content)
		}
	}
	if users != 3 || strings.Join(inputs, "|") != `{"n":1}|(continued)|(continued)` {
		t.Fatalf("runs = %d with user steps %v, want three: the start, then two continuations whose step carries no data (the input travels in state, finished = 3 shows it arrived)", users, inputs)
	}
	if n := len(r.eventTypes(ag.ID, "stage")); n != 3 {
		t.Fatalf("%d stage events, want one per run", n)
	}
	// Continuing is not finishing: the instance reports completed once, at
	// the end of the last run, and never between runs.
	completed := 0
	for _, ev := range r.eventTypes(ag.ID, "status") {
		if ev["to"] == string(StatusCompleted) {
			completed++
		}
	}
	if completed != 1 {
		t.Fatalf("%d completed status events, want exactly one (an intermediate run reported completed)", completed)
	}
}

// A script that threw after asking to continue did not end well, so the
// continuation it staged must not happen. CheckWorkflow does not let a
// published script write that (continueAsNew must be the last thing it does),
// so the definition is inserted past it: the commit must hold on its own,
// because a stored version may come from before a rule existed.
func TestWorkflow_ContinueAsNewIsDroppedWhenTheRunFails(t *testing.T) {
	r := newRig(t, nil)
	if _, err := r.pool.Exec(context.Background(),
		`INSERT INTO definitions (tenant_id, id, version, model, kind, code) VALUES ($1, 'late', 1, '', 'workflow', $2)`,
		r.tenant.ID, "continueAsNew({ go: false });\nthrow new Error('after the request');"); err != nil {
		t.Fatal(err)
	}
	r.run()
	ag := r.startInstance("late", `{"go": true}`)
	eventually(t, "the instance to fail", wait, func() bool { return r.agent(ag.ID).Status == StatusFailed })
	if n := r.count(`SELECT count(*) FROM agent_inbox WHERE agent_id = $1`, ag.ID); n != 1 {
		t.Fatalf("inbox rows = %d, want only the start", n)
	}
}

// A continuation staged before a wait must survive the wait. The phase that
// asked for it suspends and does not answer, so its commit must not leave the
// cache record that says the call ran: the rerun would skip the handler and
// the continuation would never be staged by the phase that does answer. As
// with the failure guard, the definition is inserted past CheckWorkflow, which
// only accepts a continueAsNew that nothing follows.
func TestWorkflow_ContinueAsNewSurvivesALaterWait(t *testing.T) {
	r := newRig(t, nil)
	if _, err := r.pool.Exec(context.Background(),
		`INSERT INTO definitions (tenant_id, id, version, model, kind, code) VALUES ($1, 'waits', 1, '', 'workflow', $2)`,
		r.tenant.ID, "if (input.n < 2) { continueAsNew({ n: input.n + 1 }); sleep(1500); }\nreturn input.n;"); err != nil {
		t.Fatal(err)
	}
	r.run()
	ag := r.startInstance("waits", `{"n": 1}`)
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	if got.Output == nil || *got.Output != "2" {
		t.Fatalf("output = %v, want \"2\": the run that continued must have run with n = 2", got.Output)
	}
}

// What a workflow instance is told after it started is not a message: it
// would start an agent run in a session of program runs.
func TestWorkflow_RefusesMessages(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Workers = 0 })
	r.defineWorkflow("quiet", `return 1;`)
	ag := r.startInstance("quiet", `null`)
	ctx := context.Background()
	if err := r.eng.Message(ctx, r.tenant.ID, ag.ID, "hello"); !errors.Is(err, ErrState) {
		t.Fatalf("Message = %v, want ErrState", err)
	}
	if n := r.count(`SELECT count(*) FROM agent_inbox WHERE agent_id = $1`, ag.ID); n != 1 {
		t.Fatalf("a refused message was stored: %d inbox rows", n)
	}
	if err := r.eng.Pause(ctx, r.tenant.ID, ag.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.eng.Resume(ctx, r.tenant.ID, ag.ID, "hello"); !errors.Is(err, ErrState) {
		t.Fatalf("Resume with a message = %v, want ErrState", err)
	}
	if err := r.eng.Resume(ctx, r.tenant.ID, ag.ID, ""); err != nil {
		t.Fatalf("Resume without one: %v", err)
	}
}

func TestWorkflow_StartChecksWhatItIsGiven(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Workers = 0 })
	r.defineWorkflow("wf", `return 1;`)
	r.define("clerk", nil, Limits{})
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		spec StartSpec
		want string
	}{
		{"workflow without input", StartSpec{Definition: "wf"}, "needs an Input"},
		{"workflow with a message", StartSpec{Definition: "wf", Message: "hi"}, "not a Message"},
		{"workflow with initial state", StartSpec{Definition: "wf", Input: json.RawMessage(`1`), InitialState: json.RawMessage(`{}`)}, "InitialState"},
		{"workflow with input that is not JSON", StartSpec{Definition: "wf", Input: json.RawMessage(`{nope`)}, "must be JSON"},
		{"agent with both", StartSpec{Definition: "clerk", Message: "hi", Input: json.RawMessage(`1`)}, "not both"},
		{"agent with neither", StartSpec{Definition: "clerk"}, "first message"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := r.eng.Start(ctx, r.tenant.ID, tc.spec)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Start = %v, want an error saying %q", err, tc.want)
			}
		})
	}
	// An agent's input is its first message: a string as it is, else JSON.
	a, err := r.eng.Start(ctx, r.tenant.ID, StartSpec{Definition: "clerk", Input: json.RawMessage(`{"a":1}`)})
	if err != nil {
		t.Fatal(err)
	}
	var body string
	if err := r.pool.QueryRow(ctx, `SELECT body FROM agent_inbox WHERE agent_id = $1`, a.ID).Scan(&body); err != nil || body != "{\n  \"a\": 1\n}" {
		t.Fatalf("body = %q (%v)", body, err)
	}
}

func TestWorkflow_PutDefinition(t *testing.T) {
	r := newRig(t, func(o *Options) { o.Workers = 0 })
	r.define("clerk", nil, Limits{})
	ctx := context.Background()
	put := func(d Definition) (Definition, error) { return r.eng.PutDefinition(ctx, r.tenant.ID, d) }

	d, err := put(Definition{ID: "wf", Kind: KindWorkflow, Description: "d", Code: `return agent("clerk", input);`, Agents: map[string]int{"clerk": 0}})
	if err != nil {
		t.Fatal(err)
	}
	if d.Agents["clerk"] != 1 || d.CodeHash == "" || d.Model != "" {
		t.Fatalf("definition = %+v: the agent must be pinned to a version and the code hashed", d)
	}
	r.define("clerk", nil, Limits{}) // clerk is now at version 2
	got, err := loadDefinition(ctx, r.pool, r.tenant.ID, "wf", d.Version)
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != KindWorkflow || got.Code != d.Code || got.CodeHash != d.CodeHash || got.Description != "d" || got.Agents["clerk"] != 1 {
		t.Fatalf("loaded = %+v", got)
	}
	if d2, err := put(Definition{ID: "wf", Kind: KindWorkflow, Code: `return agent("clerk", input);`, Agents: map[string]int{"clerk": 0}}); err != nil || d2.Agents["clerk"] != 2 || d2.Version != 2 {
		t.Fatalf("second version = %+v, %v: an unpinned name means the latest at publish", d2, err)
	}

	for _, tc := range []struct {
		name string
		def  Definition
		want string
	}{
		{"no code", Definition{ID: "x", Kind: KindWorkflow}, "needs code"},
		{"static rule", Definition{ID: "x", Kind: KindWorkflow, Code: `if (input.a) { return 1; }`}, "when("},
		{"undeclared agent", Definition{ID: "x", Kind: KindWorkflow, Code: `return agent("clerk", 1);`}, "clerk"},
		{"unknown agent", Definition{ID: "x", Kind: KindWorkflow, Code: `return agent("ghost", 1);`, Agents: map[string]int{"ghost": 0}}, "ghost"},
		{"unknown version", Definition{ID: "x", Kind: KindWorkflow, Code: `return agent("clerk", 1);`, Agents: map[string]int{"clerk": 9}}, "clerk@9"},
		{"the sandbox's own check", Definition{ID: "x", Kind: KindWorkflow, Code: `return (function(){}).constructor("return 1")();`}, ""},
		{"ai pack", Definition{ID: "x", Kind: KindWorkflow, Code: `return 1;`, Packs: []string{"ai"}}, "agent"},
		{"code on an agent", Definition{ID: "x", Model: "m", Code: `return 1;`}, "workflow"},
		{"agent without a model", Definition{ID: "x"}, "Model"},
		{"unknown kind", Definition{ID: "x", Kind: "saga", Model: "m"}, "kind"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := put(tc.def)
			if !errors.Is(err, ErrInvalidDefinition) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("PutDefinition = %v, want ErrInvalidDefinition saying %q", err, tc.want)
			}
		})
	}
	// A workflow cannot name a workflow.
	if _, err := put(Definition{ID: "outer", Kind: KindWorkflow, Code: `return agent("wf", 1);`, Agents: map[string]int{"wf": 0}}); !errors.Is(err, ErrInvalidDefinition) || !strings.Contains(err.Error(), "only agents") {
		t.Fatalf("a workflow naming a workflow = %v", err)
	}
}

// The library keeps the current stage in a JavaScript variable that lives as
// long as the sandbox, and a sandbox can be reused. __wfBegin is what keeps
// one run's stage from being the next run's.
func TestWorkflow_LibraryStateIsResetPerRun(t *testing.T) {
	sb := sandbox.New(workflowPack(&effectStage{}))
	sb.SetSession(sandbox.Session{ID: "s", Seq: 1})
	run := func(code string) string {
		t.Helper()
		out, err := sb.Execute(code)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	run(`stage("first"); log(__wfStage())`)
	if got := run(`log(__wfStage())`); !strings.Contains(got, "first") {
		t.Fatalf("setup: the stage should outlive a script in one sandbox, got %q", got)
	}
	if got := run(`__wfBegin(1); log(__wfStage())`); strings.Contains(got, "first") {
		t.Fatalf("__wfBegin left the previous run's stage: %q", got)
	}
}

func TestWorkflow_MsParsesDurations(t *testing.T) {
	sb := sandbox.New(workflowPack(&effectStage{}))
	for in, want := range map[string]string{`"30d"`: "2592000000", `"1.5h"`: "5400000", `"500ms"`: "500", `"10s"`: "10000", `"15m"`: "900000", `42`: "42"} {
		out, err := sb.Execute("log(ms(" + in + "))")
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("ms(%s) = %q, %v; want %s", in, out, err, want)
		}
	}
	if _, err := sb.Execute(`ms("soon")`); err == nil {
		t.Error(`ms("soon") did not throw`)
	}
}

// The workflow pack is held to the rule every pack is: each function has a
// Class, and states Simulate or NoSimulation.
func TestWorkflow_PackSimulationGaps(t *testing.T) {
	sb := sandbox.New(workflowPack(&effectStage{}))
	if gaps := sandbox.SimulationGaps(sb.Specs()); len(gaps) > 0 {
		t.Fatalf("simulation gaps in the workflow pack: %v", gaps)
	}
	names := map[string]bool{}
	for _, sp := range sb.Specs() {
		names[sp.Name] = true
	}
	for n := range wfBuiltins {
		if !names[n] {
			t.Errorf("wfBuiltins names %s, which the pack does not bind", n)
		}
	}
	if !names[wfApprove] || wfBuiltins[wfApprove] {
		t.Errorf("%s must be bound and must not be a builtin: it is asked every time and its cache record is not deferred", wfApprove)
	}
	if len(names) != len(wfBuiltins)+1 {
		t.Errorf("the pack binds %v but wfBuiltins lists %d: workflowPolicy would ask about the difference", names, len(wfBuiltins))
	}
}
