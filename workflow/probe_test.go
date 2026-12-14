package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// probeClient is the "real" model of a probe test: it answers per call from a
// function, reports tokens so the meter has something to price, and remembers
// every request.
type probeClient struct {
	calls atomic.Int64
	reply func(n int) (string, error)
	in    int
	out   int

	mu   sync.Mutex
	reqs []llm.CompletionRequest
}

func (c *probeClient) Name() string { return "probe-fake" }

func (c *probeClient) answer(req llm.CompletionRequest) (llm.CompletionResponse, error) {
	n := int(c.calls.Add(1))
	c.mu.Lock()
	c.reqs = append(c.reqs, req)
	c.mu.Unlock()
	text, err := c.reply(n)
	return llm.CompletionResponse{Content: text, InputTokens: c.in, OutputTokens: c.out}, err
}

func (c *probeClient) Complete(_ context.Context, req llm.CompletionRequest) (llm.CompletionResponse, error) {
	return c.answer(req)
}

func (c *probeClient) Stream(_ context.Context, req llm.CompletionRequest, on func(string)) (llm.CompletionResponse, error) {
	r, err := c.answer(req)
	if err == nil && on != nil {
		on(r.Content)
	}
	return r, err
}

// oneMicroPerToken makes a call's cost its token count, so a cap is a call count.
const oneMicroPerToken = `{"input_micros_per_mtok":1000000,"output_micros_per_mtok":1000000}`

func probeDef() Definition {
	return Definition{ID: "cls", Model: "m", SystemPrompt: "You classify.", Pricing: json.RawMessage(oneMicroPerToken)}
}

const probeYAML = `name: klassifizieren_probe
agent: cls
input: "Mueller 100"
model: real
probe: { runs: %d, pass: %d }
expect:
  status: completed
  answer: { json: { kunde: A } }
`

func probeScenario(t *testing.T, runs, pass int) *scenario.Scenario {
	t.Helper()
	return shadowScenario(t, fmt.Sprintf(probeYAML, runs, pass))
}

func scriptAnswering(kunde string) string {
	return fakellm.Script(`answer(JSON.stringify({kunde: "` + kunde + `"}))`)
}

// wrongOn answers right except on the listed 1-based calls. With one call per
// run and one run at a time, a call number is a run number.
func wrongOn(bad ...int) func(int) (string, error) {
	return func(n int) (string, error) {
		for _, b := range bad {
			if n == b {
				return scriptAnswering("B"), nil
			}
		}
		return scriptAnswering("A"), nil
	}
}

func probeRun(t *testing.T, r *simRig, sc *scenario.Scenario, c llm.Client, cap int64, par int) *scenario.Report {
	t.Helper()
	rep, err := Simulate(context.Background(), r.opts, SimulationInput{
		Scenario: sc, Definition: probeDef(), Probe: &Probe{Client: c, MaxCostMicros: cap, Parallel: par},
	})
	if err != nil {
		t.Fatalf("Simulate: %v", err)
	}
	return rep
}

// (a) 18 of 20 right with a threshold of 18 is met, and the report quotes it.
func TestProbe_ThresholdMet(t *testing.T) {
	r := newSimRig(t)
	c := &probeClient{reply: wrongOn(3, 11), in: 100, out: 20}
	rep := probeRun(t, r, probeScenario(t, 20, 18), c, 1_000_000, 1)
	p := rep.Summary.Probe
	if p == nil || p.Verdict != scenario.ProbeMet || p.Passed != 18 || p.Runs != 20 || p.Required != 18 || p.Errors != 0 {
		t.Fatalf("probe = %+v", p)
	}
	if p.Model != "m" || p.CostMicros != 20*120 || p.InputTokens != 2000 || p.OutputTokens != 400 {
		t.Errorf("model/cost/tokens = %q %d %d %d", p.Model, p.CostMicros, p.InputTokens, p.OutputTokens)
	}
	if c.calls.Load() != 20 {
		t.Errorf("%d model calls for 20 runs", c.calls.Load())
	}
}

// (b) 17 right is a miss: the verdict is about the model, not about errors.
func TestProbe_ThresholdMissed(t *testing.T) {
	r := newSimRig(t)
	c := &probeClient{reply: wrongOn(1, 2, 3), in: 10, out: 10}
	rep := probeRun(t, r, probeScenario(t, 20, 18), c, 1_000_000, 1)
	if p := rep.Summary.Probe; p.Verdict != scenario.ProbeMissed || p.Passed != 17 || p.Errors != 0 {
		t.Fatalf("probe = %+v", p)
	}
}

// (c) A cap reached mid-probe ends the later runs in error, the verdict is
// incomplete and not missed, and the model is never asked past the cap.
func TestProbe_CapReachedIsIncompleteAndStopsCalling(t *testing.T) {
	r := newSimRig(t)
	c := &probeClient{reply: wrongOn(), in: 100, out: 50} // 150 micros a call
	rep := probeRun(t, r, probeScenario(t, 20, 18), c, 1000, 1)
	p := rep.Summary.Probe
	if p.Verdict != scenario.ProbeIncomplete {
		t.Fatalf("verdict %q, want incomplete: %+v; run 20 %s %q", p.Verdict, p, rep.Runs[19].Status, rep.Runs[19].Failure)
	}
	// The check comes before the call: 6 calls leave 900 of 1000, the 7th
	// takes it to 1050, and nothing is asked after that.
	if n := c.calls.Load(); n != 7 {
		t.Errorf("model asked %d times, want 7", n)
	}
	if p.Passed != 7 || p.Errors != 13 {
		t.Errorf("passed %d errors %d, want 7 and 13", p.Passed, p.Errors)
	}
	t.Logf("last run %s %q", rep.Runs[19].Status, rep.Runs[19].Failure)
	if last := rep.Runs[19]; last.Status != scenario.StatusError || !strings.Contains(last.Failure, "budget") {
		t.Errorf("last run: %s %q", last.Status, last.Failure)
	}
}

// The file's own max_cost_micros caps the probe too, when it is the lower one.
func TestProbe_FileCapLowerThanCallersWins(t *testing.T) {
	r := newSimRig(t)
	c := &probeClient{reply: wrongOn(), in: 100, out: 50}
	sc := shadowScenario(t, fmt.Sprintf(probeYAML, 20, 18)+"")
	sc.Probe.MaxCostMicros = 300
	rep := probeRun(t, r, sc, c, 1_000_000, 1)
	if n := c.calls.Load(); n != 2 || rep.Summary.Probe.Verdict != scenario.ProbeIncomplete {
		t.Errorf("calls %d verdict %s", n, rep.Summary.Probe.Verdict)
	}
}

// (d) The tally says which expectation missed and how often.
func TestProbe_ChecksTally(t *testing.T) {
	r := newSimRig(t)
	c := &probeClient{reply: wrongOn(2, 4, 6), in: 1, out: 1}
	rep := probeRun(t, r, probeScenario(t, 10, 5), c, 1_000_000, 1)
	p := rep.Summary.Probe
	got := map[string]int{}
	for _, ch := range p.Checks {
		got[ch.Check] = ch.Failed
	}
	if len(p.Checks) < 2 || got["status"] != 0 || got["answer"] != 3 {
		t.Fatalf("checks = %+v", p.Checks)
	}
	if p.Checks[0].Check != "status" {
		t.Errorf("checks are not in Check order: %+v", p.Checks)
	}
}

// (f) One refusal per rule.
func TestProbe_ValidateRefusals(t *testing.T) {
	base := "name: p\nagent: cls\ninput: x\n"
	for name, c := range map[string]struct{ yaml, want string }{
		"model real needs a probe": {base + "model: real\n", "needs probe"},
		"runs 0":                   {base + "model: real\nprobe: {runs: 0}\n", "probe.runs"},
		"runs over the cap":        {base + "model: real\nprobe: {runs: 51}\n", "probe.runs"},
		"pass over runs":           {base + "model: real\nprobe: {runs: 3, pass: 4}\n", "probe.pass"},
		"pass negative":            {base + "model: real\nprobe: {runs: 3, pass: -1}\n", "probe.pass"},
		"negative cost cap":        {base + "model: real\nprobe: {runs: 3, max_cost_micros: -1}\n", "max_cost_micros"},
		"scripted model":           {base + "model: scripted\nllm: [{text: hi}]\nprobe: {runs: 3}\n", "set model: real"},
		"no model":                 {base + "probe: {runs: 3}\n", "set model: real"},
		"shadow":                   {base + "model: real\nshadow: {}\nprobe: {runs: 3}\n", "exclusive"},
		"replay":                   {"name: p\nworkflow: w\nmodel: real\nreplay: {}\nprobe: {runs: 3}\n", "exclusive"},
		"case": {base + "model: real\nprobe: {runs: 3}\ncase: {instance: i, exported_at: \"2026-01-01T00:00:00Z\"}\n",
			"exported from production"},
		"llm": {base + "model: real\nllm: [{text: hi}]\nprobe: {runs: 3}\n", "remove llm"},
	} {
		sc, err := scenario.Parse([]byte(c.yaml))
		if err == nil {
			err = sc.Validate()
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	// And what it accepts: pass defaults to runs, and 0 is a deliberate value.
	sc, err := scenario.Parse([]byte(base + "model: real\nprobe: {runs: 5}\n"))
	if err != nil || sc.Validate() != nil || sc.Probe.Required() != 5 {
		t.Errorf("default pass: %v %v", err, sc.Validate())
	}
	sc, _ = scenario.Parse([]byte(base + "model: real\nprobe: {runs: 5, pass: 0}\n"))
	if sc.Validate() != nil || sc.Probe.Required() != 0 {
		t.Errorf("pass 0: %v", sc.Validate())
	}
}

// (f, continued) Rules that need the request or the definition.
func TestProbe_SimulateRefusals(t *testing.T) {
	r := newSimRig(t)
	c := &probeClient{reply: wrongOn()}
	sc := probeScenario(t, 3, 3)
	cases := map[string]SimulationInput{
		"runs differ from the file": {Scenario: sc, Definition: probeDef(), Runs: 2, Probe: &Probe{Client: c, MaxCostMicros: 100}},
		"no cost cap":               {Scenario: sc, Definition: probeDef(), Probe: &Probe{Client: c}},
		"no client":                 {Scenario: sc, Definition: probeDef(), Probe: &Probe{MaxCostMicros: 100}},
		"parallel over the cap":     {Scenario: sc, Definition: probeDef(), Probe: &Probe{Client: c, MaxCostMicros: 100, Parallel: 9}},
		"unpriced definition":       {Scenario: sc, Definition: Definition{ID: "cls", Model: "m"}, Probe: &Probe{Client: c, MaxCostMicros: 100}},
	}
	for name, in := range cases {
		if _, err := Simulate(context.Background(), r.opts, in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Simulate(context.Background(), r.opts, SimulationInput{Scenario: sc, Definition: probeDef(), Runs: 3, Probe: &Probe{Client: c, MaxCostMicros: 100}}); err != nil {
		t.Errorf("runs equal to the file's: %v", err)
	}
	// A probe input for a scenario that is no probe would read as consent.
	plain := shadowScenario(t, "name: s\nagent: cls\ninput: x\nllm: [{text: hi}]\n")
	if _, err := Simulate(context.Background(), r.opts, SimulationInput{Scenario: plain, Definition: probeDef(), Probe: &Probe{Client: c, MaxCostMicros: 100}}); err == nil {
		t.Error("a Probe on a scripted scenario was accepted")
	}
	_, err := Simulate(context.Background(), r.opts, SimulationInput{Scenario: sc, Definition: Definition{ID: "cls", Model: "m"}, Probe: &Probe{Client: c, MaxCostMicros: 100}})
	if err == nil || !strings.Contains(err.Error(), "spends money") || strings.Contains(err.Error(), "shadow") {
		t.Errorf("unpriced text: %v", err)
	}
}

// (g) Without Probe, Simulate never asks a model, whatever Options.LLM holds.
func TestProbe_NoProbeInputNeverUsesOptionsLLM(t *testing.T) {
	r := newSimRig(t)
	c := &probeClient{reply: wrongOn()}
	r.opts.LLM = c
	_, err := Simulate(context.Background(), r.opts, SimulationInput{Scenario: probeScenario(t, 3, 3), Definition: probeDef()})
	if err == nil || !strings.Contains(err.Error(), "SimulationInput.Probe") {
		t.Fatalf("err = %v", err)
	}
	if c.calls.Load() != 0 {
		t.Errorf("the model was asked %d times", c.calls.Load())
	}
	// A scripted scenario with a client in the options does not use it either.
	sc := shadowScenario(t, "name: s\nagent: cls\ninput: x\nllm: [{script: 'answer(\"hi\")'}]\n")
	if rep, err := Simulate(context.Background(), r.opts, SimulationInput{Scenario: sc, Definition: probeDef()}); err != nil || rep.Summary.Probe != nil {
		t.Fatalf("scripted: %v", err)
	}
	if c.calls.Load() != 0 {
		t.Errorf("a scripted run asked the options' model")
	}
}

// (h) The assistant's simulate runs on the worker's options, which carry a
// client. A case can only get a model: real scenario past SubmitScenarios's
// refusal by being written behind it (an older engine, a hand edit), and
// then simulate must still refuse it and spend nothing.
func TestProbe_AuthoringSimulateIsRefusedAndSpendsNothing(t *testing.T) {
	c := &probeClient{reply: wrongOn()}
	probe := shadowScenario(t, "name: modellprobe\nworkflow: wf\ninput: { n: 1 }\nmodel: real\nprobe: { runs: 2 }\nexpect: { status: completed }\n")
	pr := newPackRig(t, nil, func(o *Options) { o.LLM = c })
	if _, err := pr.eng.SubmitScenarios(context.Background(), pr.tenant.ID, bobActor, pr.kase.ID, []*scenario.Scenario{probe}, ""); err == nil {
		t.Error("SubmitScenarios accepted a model: real scenario")
	}
	b, _ := json.Marshal([]CaseScenario{{By: "bob", Scenario: probe}})
	if _, err := pr.pool.Exec(context.Background(), `UPDATE authoring_cases SET scenarios = $2::json WHERE id = $1`, pr.kase.ID, string(b)); err != nil {
		t.Fatal(err)
	}
	sb := pr.sandboxOf(PackAuthor, pr.author)
	res := pr.mustRun(sb, pr.author, 1, `state.out = simulate(`+draftJS(checkCode)+`, ["modellprobe"])`)["out"].(map[string]any)
	if res["failed"].(float64) != 1 || res["ran"].(float64) != 1 {
		t.Fatalf("simulate = %v", res)
	}
	if b, _ := json.Marshal(res); !strings.Contains(string(b), "Probe") {
		t.Errorf("the refusal does not say why: %s", b)
	}
	if c.calls.Load() != 0 {
		t.Errorf("the assistant's simulate spent %d model calls", c.calls.Load())
	}
}

// (i) What a probe sends the model is what production sends: the requests of a
// probe over the golden's definition are the golden's bytes.
func TestProbe_SendsWhatProductionSends(t *testing.T) {
	want, err := os.ReadFile(engineGoldenPath)
	if err != nil {
		t.Fatal(err)
	}
	srv := fakellm.New(t, fakellm.Script(`log("looking"); state.n = 2;`), fakellm.Script(`answer("done " + state.n)`))
	raw, err := llm.NewOpenAI(llm.Config{APIKey: "k", BaseURL: srv.URL, MaxRetries: -1})
	if err != nil {
		t.Fatal(err)
	}
	client := withUsage{raw}
	r := newSimRig(t)
	sc := shadowScenario(t, "name: parity\nagent: plain\ninput: hello\nmodel: real\nprobe: {runs: 1}\n")
	def := Definition{ID: "plain", Model: "m", SystemPrompt: "You are a careful clerk.", Packs: []string{"markdown"}, Pricing: json.RawMessage(oneMicroPerToken)}
	rep, err := Simulate(context.Background(), r.opts, SimulationInput{Scenario: sc, Definition: def, Probe: &Probe{Client: client, MaxCostMicros: 1000}})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Runs[0].Status != scenario.StatusCompleted {
		t.Fatalf("run: %s %s", rep.Runs[0].Status, rep.Runs[0].Failure)
	}
	var bodies []json.RawMessage
	for _, b := range srv.Requests() {
		bodies = append(bodies, json.RawMessage(b))
	}
	got, _ := json.MarshalIndent(bodies, "", "  ")
	got = append(got, '\n')
	if !bytes.Equal(got, want) {
		t.Errorf("a probe showed the model something else than production does\n got: %s\nwant: %s", got, want)
	}
}

const probeWorkflowDef = `{"id":"probewf","kind":"workflow","agents":["cls@1"],"code":"const k = agent('cls', {text: input.text}); return k;"}`

func probeWF(t *testing.T, y string) *scenario.Scenario {
	t.Helper()
	return shadowScenario(t, "name: wfprobe\nworkflow: probewf\ninput: { text: hi }\nmodel: real\nprobe: { runs: 2 }\n"+y)
}

// (j) A workflow probe asks the real model for the child nobody stubbed.
func TestProbe_WorkflowRunsUnansweredChildOnTheRealClient(t *testing.T) {
	r := newSimRig(t)
	wf, err := ParseDraft([]byte(probeWorkflowDef))
	if err != nil {
		t.Fatal(err)
	}
	c := &probeClient{reply: wrongOn(), in: 10, out: 10}
	sc := probeWF(t, "expect: { status: completed }\n")
	rep, err := Simulate(context.Background(), r.opts, SimulationInput{
		Scenario: sc, Definition: wf, Agents: map[string]Definition{"cls": probeDef()},
		Probe: &Probe{Client: c, MaxCostMicros: 10_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if p := rep.Summary.Probe; p.Verdict != scenario.ProbeMet || p.Model != "m" || p.CostMicros != 2*20 {
		t.Fatalf("probe = %+v (run 1: %s %s)", p, rep.Runs[0].Status, rep.Runs[0].Failure)
	}
	if c.calls.Load() != 2 {
		t.Errorf("%d calls, want one per run for the child", c.calls.Load())
	}

	// Stubbed: the child never reaches the client, and with nothing else to
	// ask the probe measures nothing and is refused.
	c2 := &probeClient{reply: wrongOn()}
	stub := probeWF(t, "agents: { cls: { returns: ok } }\nexpect: { status: completed }\n")
	_, err = Simulate(context.Background(), r.opts, SimulationInput{
		Scenario: stub, Definition: wf, Agents: map[string]Definition{"cls": probeDef()},
		Probe: &Probe{Client: c2, MaxCostMicros: 10_000},
	})
	if err == nil || !strings.Contains(err.Error(), "asks no model") {
		t.Fatalf("all-stubbed probe: %v", err)
	}
	if c2.calls.Load() != 0 {
		t.Errorf("a refused probe asked the model")
	}
	// A child without a definition cannot run for real either.
	if _, err := Simulate(context.Background(), r.opts, SimulationInput{Scenario: sc, Definition: wf, Probe: &Probe{Client: c2, MaxCostMicros: 10_000}}); err == nil {
		t.Error("a probe whose child has no definition was accepted")
	}
}

// (k) --parallel changes how many runs overlap, never the report's order.
func TestProbe_ParallelKeepsRunOrder(t *testing.T) {
	r := newSimRig(t)
	var reports []*scenario.Report
	for _, par := range []int{1, 4} {
		c := &probeClient{reply: wrongOn(), in: 5, out: 5}
		reports = append(reports, probeRun(t, r, probeScenario(t, 12, 12), c, 1_000_000, par))
	}
	for i, rep := range reports {
		for j, run := range rep.Runs {
			if run.Run != j+1 {
				t.Errorf("parallel report %d: position %d holds run %d", i, j, run.Run)
			}
		}
	}
	a, _ := json.Marshal(reports[0].Summary)
	b, _ := json.Marshal(reports[1].Summary)
	if !bytes.Equal(a, b) {
		t.Errorf("summaries differ: %s vs %s", a, b)
	}
}

// (l) A probe's world is made up: a Read or External is a gap, never real,
// even when its pack declared the call safe to run for real.
func TestProbe_NeverRunsAReadForReal(t *testing.T) {
	r := newSimRig(t)
	r.caps.add("declared", sandbox.FuncSpec{Name: "declared", Class: sandbox.Read, Shadow: "reads the order table and leaves no trace of the read",
		Handler: func(sandbox.Call) (any, error) { return "real data", nil }})
	c := &probeClient{reply: func(int) (string, error) {
		return fakellm.Script(`let s; try { s = declared() } catch (e) { s = "refused" } answer(String(s))`), nil
	}, in: 5, out: 5}
	def := probeDef()
	def.Packs = []string{"declared"}
	sc := shadowScenario(t, "name: readprobe\nagent: cls\ninput: x\nmodel: real\nprobe: {runs: 1}\n")
	rep, err := Simulate(context.Background(), r.opts, SimulationInput{Scenario: sc, Definition: def, Probe: &Probe{Client: c, MaxCostMicros: 1000}})
	if err != nil {
		t.Fatal(err)
	}
	if n := r.caps.real["declared"].Load(); n != 0 {
		t.Errorf("a Read ran for real %d times in a probe", n)
	}
	if res := rep.Runs[0]; strings.Contains(res.Answer, "real data") || gapFor(res, "declared") == nil {
		t.Errorf("answer %q gaps %+v", res.Answer, res.Gaps)
	}
}

// A probe reports a probe; every other report is the one it always was.
func TestProbe_ReportOfAScriptedRunHasNoProbeKey(t *testing.T) {
	r := newSimRig(t)
	sc := shadowScenario(t, "name: s\nagent: cls\ninput: x\nllm: [{script: 'answer(\"hi\")'}]\n")
	b, err := json.Marshal(r.run(sc, probeDef(), "", 1))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"probe"`) {
		t.Errorf("a scripted report grew a probe key: %s", b)
	}
}

// A provider failure that outlasts the loop's retries is an error run, not a
// miss: the prompt did not get worse because the provider did.
func TestProbe_ProviderFailureIsIncompleteNotMissed(t *testing.T) {
	r := newSimRig(t)
	c := &probeClient{reply: func(n int) (string, error) {
		if n > 2 {
			return "", fmt.Errorf("provider down")
		}
		return scriptAnswering("A"), nil
	}, in: 1, out: 1}
	rep := probeRun(t, r, probeScenario(t, 5, 5), c, 1_000_000, 1)
	if p := rep.Summary.Probe; p.Verdict != scenario.ProbeIncomplete || p.Errors == 0 {
		t.Fatalf("probe = %+v; run 5: %s %q", p, rep.Runs[4].Status, rep.Runs[4].Failure)
	}
}

// Until the server has a probe budget, a probe is not queued at all: a queued
// one would only fail in the worker, and the first server path that spends
// should come with its ledger.
func TestProbe_StartSimulationRefusesAProbe(t *testing.T) {
	s := newSimAPI(t, nil)
	sc := shadowScenario(t, "name: p\nagent: thinker\ninput: x\nmodel: real\nprobe: {runs: 2}\n")
	_, err := s.eng.StartSimulation(context.Background(), s.tenant.ID, s.actor, SimulationRequest{Scenario: sc})
	var inv *InvalidError
	if !errors.As(err, &inv) || !strings.Contains(err.Error(), "workflow simulate --probe") {
		t.Fatalf("err = %v", err)
	}
	if n := s.count(`SELECT count(*) FROM simulations`); n != 0 {
		t.Errorf("%d simulations stored", n)
	}
}

// withUsage adds the token counts a fake endpoint leaves out, so the meter has
// something to price; the request on the wire is untouched.
type withUsage struct{ llm.Client }

func (w withUsage) Stream(ctx context.Context, req llm.CompletionRequest, on func(string)) (llm.CompletionResponse, error) {
	r, err := w.Client.Stream(ctx, req, on)
	r.InputTokens, r.OutputTokens = 1, 1
	return r, err
}

func (w withUsage) Complete(ctx context.Context, req llm.CompletionRequest) (llm.CompletionResponse, error) {
	r, err := w.Client.Complete(ctx, req)
	r.InputTokens, r.OutputTokens = 1, 1
	return r, err
}

// A scripted child's ai() must not be freed just because a sibling runs on the
// real client: it would spend the real model and eat the child's own replies.
func TestProbe_ScriptedChildAIIsNotFreed(t *testing.T) {
	r := newSimRig(t)
	wf, err := ParseDraft([]byte(`{"id":"two","kind":"workflow","agents":["cls@1","scr@1"],"code":"const a = agent('cls', {t: 1}); const b = agent('scr', {t: 2}); return [a, b];"}`))
	if err != nil {
		t.Fatal(err)
	}
	scr := Definition{ID: "scr", Model: "m", SystemPrompt: "x", Packs: []string{"ai"}}
	sc := shadowScenario(t, `name: two
workflow: two
input: {}
model: real
probe: { runs: 2 }
agents:
  scr:
    llm:
      - script: 'let s; try { s = ai("q") } catch (e) { s = "refused" } answer(String(s))'
expect: { status: completed }
`)
	c := &probeClient{reply: wrongOn(), in: 10, out: 10}
	rep, err := Simulate(context.Background(), r.opts, SimulationInput{
		Scenario: sc, Definition: wf, Agents: map[string]Definition{"cls": probeDef(), "scr": scr},
		Probe: &Probe{Client: c, MaxCostMicros: 100_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := c.calls.Load(); n != 2 {
		t.Errorf("real client asked %d times, want 2 (the real child once per run)", n)
	}
	for _, run := range rep.Runs {
		a := agentNamed(run, "scr")
		if a == nil || a.Answer != "refused" || gapFor(run, "ai") == nil {
			t.Errorf("run %d: scripted child %+v gaps %+v", run.Run, a, run.Gaps)
		}
	}
}

// A refused budget is incomplete however the run ends. Scenario A: an agent
// catches the refusal of its own ai() and answers anyway.
func TestProbe_CaughtBudgetRefusalStillMakesTheRunAnError(t *testing.T) {
	r := newSimRig(t)
	c := &probeClient{reply: func(int) (string, error) {
		return fakellm.Script(`let s; try { s = ai("q") } catch (e) { s = "caught" } answer(JSON.stringify({kunde: "A"}))`), nil
	}, in: 100, out: 50}
	def := probeDef()
	def.Packs = []string{"ai"}
	rep, err := Simulate(context.Background(), r.opts, SimulationInput{
		Scenario: probeScenario(t, 1, 1), Definition: def, Probe: &Probe{Client: c, MaxCostMicros: 150},
	})
	if err != nil {
		t.Fatal(err)
	}
	if p := rep.Summary.Probe; p.Verdict != scenario.ProbeIncomplete || p.Errors != 1 {
		t.Fatalf("probe = %+v; run 1 %s %q", p, rep.Runs[0].Status, rep.Runs[0].Failure)
	}
}

// Scenario B: a workflow whose child ran out of budget.
func TestProbe_ChildBudgetRefusalInAWorkflowIsIncomplete(t *testing.T) {
	r := newSimRig(t)
	wf, err := ParseDraft([]byte(probeWorkflowDef))
	if err != nil {
		t.Fatal(err)
	}
	// The child needs two turns, and the cap allows one.
	c := &probeClient{reply: func(n int) (string, error) {
		if n == 1 {
			return fakellm.Script(`log("looking")`), nil
		}
		return scriptAnswering("A"), nil
	}, in: 100, out: 50}
	sc := probeWF(t, "expect: { allow_gaps: true }\n")
	sc.Probe.Runs = 1
	rep, err := Simulate(context.Background(), r.opts, SimulationInput{
		Scenario: sc, Definition: wf, Agents: map[string]Definition{"cls": probeDef()},
		Probe: &Probe{Client: c, MaxCostMicros: 150},
	})
	if err != nil {
		t.Fatal(err)
	}
	if p := rep.Summary.Probe; p.Verdict != scenario.ProbeIncomplete || rep.Runs[0].Status != scenario.StatusError {
		t.Fatalf("probe = %+v; run 1 %s %q", p, rep.Runs[0].Status, rep.Runs[0].Failure)
	}
}

// A response without usage would make every call free and the cap would never
// hold, so it ends the probe instead.
func TestProbe_AResponseWithoutUsageStopsTheProbe(t *testing.T) {
	r := newSimRig(t)
	c := &probeClient{reply: wrongOn()} // in and out are zero
	rep := probeRun(t, r, probeScenario(t, 5, 1), c, 1_000_000, 1)
	p := rep.Summary.Probe
	if p.Verdict != scenario.ProbeIncomplete || c.calls.Load() != 1 || !strings.Contains(rep.Runs[0].Failure, "did not report usage") {
		t.Fatalf("probe = %+v calls %d run 1 %q", p, c.calls.Load(), rep.Runs[0].Failure)
	}
}
