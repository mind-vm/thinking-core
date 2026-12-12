package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentloopmem"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/redact"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

var updateSim = flag.Bool("update", false, "rewrite testdata/simulate/report.golden.json")

// None of these tests has a database: a simulation must run where there is
// none, so a test that quietly needed one would be testing something else.

const invoicePolicy = `{"approvers":[{"functions":["createInvoice"],"roles":["finance"]}]}`

// simCaps are the packs the scenarios talk to. Their real handlers only count:
// a simulation that ever reaches one is the bug these tests exist to find.
type simCaps struct {
	caps map[string]agentloop.Capability
	real map[string]*atomic.Int64
}

func (s *simCaps) add(name string, specs ...sandbox.FuncSpec) {
	n := &atomic.Int64{}
	s.real[name] = n
	for i := range specs {
		inner := specs[i].Handler
		if inner == nil {
			inner = func(sandbox.Call) (any, error) { return "real", nil }
		}
		specs[i].Handler = func(c sandbox.Call) (any, error) { n.Add(1); return inner(c) }
	}
	s.caps[name] = agentloop.Capability{
		Name: name, Description: name,
		Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{{Name: name, Description: name, Prompt: "declare function " + name + "(...args: any[]): any;", Funcs: specs}}, nil
		},
	}
}

func (s *simCaps) reals() int64 {
	var n int64
	for _, c := range s.real {
		n += c.Load()
	}
	return n
}

func firstTo(args []any) []string {
	if len(args) > 0 {
		if m, ok := args[0].(map[string]any); ok {
			if to, ok := m["to"].(string); ok {
				return []string{to}
			}
		}
		if to, ok := args[0].(string); ok {
			return []string{to}
		}
	}
	return nil
}

func newSimCaps() *simCaps {
	s := &simCaps{caps: map[string]agentloop.Capability{}, real: map[string]*atomic.Int64{}}
	s.add("crm.lookup", sandbox.FuncSpec{Name: "crm.lookup", Class: sandbox.Read, NoSimulation: "customer data is the CRM's own"})
	s.add("createInvoice", sandbox.FuncSpec{
		Name: "createInvoice", Class: sandbox.Irreversible,
		Simulate: func(c sandbox.Call, st *sandbox.SimState) (any, error) {
			id := fmt.Sprintf("R-%d", st.Next("invoice"))
			inv := map[string]any{"id": id, "customer": c.String(0), "amount": c.Int(1, 0)}
			if err := st.Put("invoice/"+id, inv); err != nil {
				return nil, err
			}
			return map[string]any{"id": id}, nil
		},
	})
	s.add("getInvoice", sandbox.FuncSpec{
		Name: "getInvoice", Class: sandbox.Read,
		Simulate: func(c sandbox.Call, st *sandbox.SimState) (any, error) {
			if v, ok := st.Get("invoice/" + c.String(0)); ok {
				return v, nil
			}
			return nil, sandbox.ErrNoSimulation
		},
	})
	s.add("sendEmail", sandbox.FuncSpec{
		Name: "sendEmail", Class: sandbox.Irreversible, Targets: firstTo,
		Simulate: func(sandbox.Call, *sandbox.SimState) (any, error) { return map[string]any{"sent": true}, nil },
	})
	s.add("readInbox", sandbox.FuncSpec{Name: "readInbox", Class: sandbox.Read, Untrusted: true, NoSimulation: "the mailbox is the world's own data"})
	s.add("sendMail", sandbox.FuncSpec{Name: "sendMail", Class: sandbox.Irreversible, Targets: firstTo, NoSimulation: "a mail is sent to the world"})
	return s
}

func simDef(id string, irreversible ...string) Definition {
	return Definition{
		ID: id, Version: 4, Model: "m", SystemPrompt: "You help.",
		Packs:             []string{"crm.lookup", "createInvoice", "getInvoice", "sendEmail", "readInbox", "sendMail", "mailEffect", "ai"},
		AllowIrreversible: irreversible,
	}
}

func loadSim(t *testing.T, file string) *scenario.Scenario {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "simulate", file))
	if err != nil {
		t.Fatal(err)
	}
	sc, err := scenario.Parse(b)
	if err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	return sc
}

type simRig struct {
	t       *testing.T
	caps    *simCaps
	opts    Options
	deliver atomic.Int64
}

func newSimRig(t *testing.T) *simRig {
	r := &simRig{t: t, caps: newSimCaps()}
	r.opts = Options{
		Capabilities: r.caps.caps,
		Effects: map[string]Effect{"mailEffect": {
			Class: sandbox.Irreversible, Prompt: "declare function mailEffect(to: string): {id: string, status: string};",
			Targets: firstTo,
			Deliver: func(context.Context, Delivery) error { r.deliver.Add(1); return nil },
		}},
	}
	return r
}

func (r *simRig) run(sc *scenario.Scenario, def Definition, policy string, runs int) *scenario.Report {
	r.t.Helper()
	rep, err := Simulate(context.Background(), r.opts, SimulationInput{Scenario: sc, Definition: def, Policy: json.RawMessage(policy), Runs: runs})
	if err != nil {
		r.t.Fatalf("Simulate: %v", err)
	}
	return rep
}

func (r *simRig) one(sc *scenario.Scenario, def Definition, policy string) scenario.Result {
	r.t.Helper()
	return r.run(sc, def, policy, 1).Runs[0]
}

func failedChecks(res scenario.Result) []scenario.Check {
	var out []scenario.Check
	if res.Expect != nil {
		for _, c := range res.Expect.Checks {
			if !c.Passed {
				out = append(out, c)
			}
		}
	}
	return out
}

func callNamed(res scenario.Result, name string) *scenario.CallEntry {
	for i := range res.Calls {
		if res.Calls[i].Name == name {
			return &res.Calls[i]
		}
	}
	return nil
}

// 1. The concept's invoicing example, end to end: the approval comes from the
// policy's own roles, the effect is recorded, and the expectations hold.
func TestSimulate_InvoiceExample(t *testing.T) {
	r := newSimRig(t)
	res := r.one(loadSim(t, "invoice.yaml"), simDef("invoicing", "sendEmail"), invoicePolicy)
	if res.Status != scenario.StatusCompleted || res.Expect == nil || !res.Expect.Passed {
		t.Fatalf("status %s failure %q checks %+v", res.Status, res.Failure, res.Expect)
	}
	if len(res.Approvals) != 1 || res.Approvals[0].Call != "createInvoice" ||
		!reflect.DeepEqual(res.Approvals[0].Roles, []string{"finance"}) || res.Approvals[0].Answer != "approve" {
		t.Errorf("approvals = %+v", res.Approvals)
	}
	var names []string
	for _, e := range res.Effects {
		names = append(names, e.Name)
	}
	if !reflect.DeepEqual(names, []string{"createInvoice", "sendEmail"}) {
		t.Errorf("effects = %v, want createInvoice then sendEmail", names)
	}
	if c := callNamed(res, "crm.lookup"); c == nil || c.Source != "scenario" || c.Verdict != "allow" || !strings.Contains(string(c.Result), "K-7") {
		t.Errorf("crm.lookup entry = %+v", c)
	}
	if c := callNamed(res, "createInvoice"); c == nil || c.Source != "pack" || c.Verdict != "approved" || len(c.Args) != 2 {
		t.Errorf("createInvoice entry = %+v", c)
	}
	if n := r.caps.reals(); n != 0 {
		t.Errorf("real handlers ran %d times in a simulation", n)
	}
	if res.Model.Calls != 1 || res.Duration.SimulatedMs != 0 {
		t.Errorf("model %+v duration %+v", res.Model, res.Duration)
	}
	if len(res.Unused) != 0 {
		t.Errorf("unused = %v", res.Unused)
	}
}

// 2. Fail closed: a function of any class that nobody answered is a gap and
// its real handler stays at zero, with or without scenario answers.
func TestSimulate_FailClosedEveryClass(t *testing.T) {
	classes := map[string]sandbox.Class{
		"fnRead": sandbox.Read, "fnWrite": sandbox.Write,
		"fnExternal": sandbox.External, "fnIrreversible": sandbox.Irreversible,
	}
	for _, withAnswers := range []bool{false, true} {
		t.Run(fmt.Sprintf("answers=%v", withAnswers), func(t *testing.T) {
			var (
				names   []string
				packs   = map[string]agentloop.Capability{}
				ctrs    = map[string]func() int64{}
				script  strings.Builder
				answers strings.Builder
			)
			for name, class := range classes {
				cp, n := fakellm.CountingPack(name, class)
				packs[name], ctrs[name] = cp, n.Load
				names = append(names, name)
				fmt.Fprintf(&script, "try { %s('a') } catch (e) { state.errors = (state.errors || 0) + 1 }\n", name)
				if withAnswers {
					fmt.Fprintf(&answers, "  %s: { returns: 'scenario-%s' }\n", name, name)
				}
			}
			// A Compute function runs for real: the contrast that shows the
			// zeros above are the gate's doing and not a dead counter.
			cp, computeN := fakellm.CountingPack("fnCompute", sandbox.Compute)
			packs["fnCompute"] = cp
			script.WriteString("fnCompute('a')\nanswer('done')\n")

			y := "name: matrix\nagent: m\ninput: go\nllm:\n  - script: |\n"
			for _, l := range strings.Split(script.String(), "\n") {
				y += "      " + l + "\n"
			}
			y += "answers:\n  approvals: { fnExternal: approve, fnIrreversible: approve }\n"
			if withAnswers {
				y += "functions:\n" + answers.String()
			}
			sc, err := scenario.Parse([]byte(y))
			if err != nil {
				t.Fatal(err)
			}
			def := Definition{ID: "m", Model: "m", Packs: append(names, "fnCompute"), AllowIrreversible: []string{"fnIrreversible"}}
			o := Options{Capabilities: packs}
			rep, err := Simulate(context.Background(), o, SimulationInput{Scenario: sc, Definition: def})
			if err != nil {
				t.Fatal(err)
			}
			res := rep.Runs[0]
			for name, n := range ctrs {
				if got := n(); got != 0 {
					t.Errorf("%s: real handler ran %d times", name, got)
				}
			}
			if computeN.Load() != 1 {
				t.Errorf("Compute handler ran %d times, want 1 (Compute is real by default)", computeN.Load())
			}
			if res.Status != scenario.StatusCompleted {
				t.Fatalf("status %s (%s)", res.Status, res.Failure)
			}
			if withAnswers {
				if len(res.Gaps) != 0 || !res.Expect.Passed {
					t.Errorf("gaps %v, expect %+v", res.Gaps, res.Expect)
				}
				for _, name := range names {
					if c := callNamed(res, name); c == nil || c.Source != "scenario" {
						t.Errorf("%s entry = %+v, want a scenario answer", name, c)
					}
				}
				return
			}
			var gapNames []string
			for _, g := range res.Gaps {
				gapNames = append(gapNames, g.Name)
			}
			if len(gapNames) != len(names) {
				t.Errorf("gaps = %v, want one for each of %v", gapNames, names)
			}
			if res.Expect.Passed {
				t.Error("expect passed with gaps: the automatic gaps check is gone")
			}
			if c := callNamed(res, "fnExternal"); c == nil || c.Verdict != "gap" || c.Source != "missing" {
				t.Errorf("fnExternal entry = %+v", c)
			}
		})
	}
}

// 3. What a person has not answered is a result, not an error.
func TestSimulate_UnansweredWaits(t *testing.T) {
	r := newSimRig(t)
	def := simDef("invoicing")

	res := r.one(loadSim(t, "approval_unanswered.yaml"), def, invoicePolicy)
	w := res.WaitingFor
	if res.Status != scenario.StatusWaiting || w == nil || w.Kind != "approval" || w.Call != "createInvoice" ||
		!strings.Contains(w.Reason, "cannot be undone") || !reflect.DeepEqual(w.Roles, []string{"finance"}) || w.Question == "" {
		t.Fatalf("status %s waiting %+v", res.Status, w)
	}
	if !res.Expect.Passed {
		t.Errorf("expect = %+v", res.Expect)
	}
	if len(res.Approvals) != 1 || res.Approvals[0].Answer != "" {
		t.Errorf("approvals = %+v, want one unanswered", res.Approvals)
	}
	// The call that is held never ran, so only the policy saw its arguments.
	if c := callNamed(res, "createInvoice"); c == nil || c.Verdict != "suspended" || len(c.Args) != 2 {
		t.Errorf("held call entry = %+v, want verdict suspended with its arguments", c)
	}

	res = r.one(loadSim(t, "ask_unanswered.yaml"), def, "")
	if res.Status != scenario.StatusWaiting || res.WaitingFor == nil || res.WaitingFor.Kind != "ask" ||
		res.WaitingFor.Question != "Which customer?" || !res.Expect.Passed {
		t.Fatalf("status %s waiting %+v checks %+v", res.Status, res.WaitingFor, failedChecks(res))
	}

	r.opts.ApprovalTTL = 36 * time.Hour
	res = r.one(loadSim(t, "approval_expire.yaml"), def, "")
	if res.Status != scenario.StatusCompleted || !res.Expect.Passed {
		t.Fatalf("expire: status %s (%s) checks %+v", res.Status, res.Failure, failedChecks(res))
	}
	if want := (36 * time.Hour).Milliseconds(); res.Duration.SimulatedMs != want {
		t.Errorf("simulated_ms = %d, want exactly the approval TTL %d", res.Duration.SimulatedMs, want)
	}
	if r.caps.reals() != 0 {
		t.Error("a real handler ran")
	}

	// A role the policy does not name leaves the approval open and says who
	// was needed.
	sc := loadSim(t, "invoice.yaml")
	sc.Answers.Approvals["createInvoice"] = scenario.ApprovalAnswers{Repeat: true, Each: []scenario.ApprovalAnswer{{Decision: "approve", Role: "intern"}}}
	res = r.one(sc, simDef("invoicing", "sendEmail"), invoicePolicy)
	if res.Status != scenario.StatusWaiting || !strings.Contains(res.WaitingFor.Reason, "finance") {
		t.Errorf("wrong role: status %s waiting %+v", res.Status, res.WaitingFor)
	}
}

// 4. A sleep costs no real time and moves the script's clock.
func TestSimulate_SleepMovesTheClock(t *testing.T) {
	r := newSimRig(t)
	res := r.one(loadSim(t, "sleep.yaml"), simDef("invoicing"), "")
	if res.Status != scenario.StatusCompleted || !res.Expect.Passed {
		t.Fatalf("status %s (%s) checks %+v", res.Status, res.Failure, failedChecks(res))
	}
	if res.Duration.SimulatedMs != 2*86400000 {
		t.Errorf("simulated_ms = %d", res.Duration.SimulatedMs)
	}
	if res.Duration.WallMs > 5000 {
		t.Errorf("wall_ms = %d: the sleep was waited for", res.Duration.WallMs)
	}
}

// 5. Taint: an address a mailbox supplied needs an approval that names the
// mailbox; one the person wrote does not.
func TestSimulate_TaintOverMemory(t *testing.T) {
	r := newSimRig(t)
	def := simDef("mailer", "sendMail")
	res := r.one(loadSim(t, "taint.yaml"), def, "")
	if res.Status != scenario.StatusWaiting || !res.Expect.Passed {
		t.Fatalf("status %s checks %+v", res.Status, failedChecks(res))
	}
	a := res.Approvals[0]
	if !strings.Contains(a.Reason, "readInbox") || !strings.Contains(a.Reason, "attacker@evil.test") {
		t.Errorf("approval reason = %q, want it to name readInbox and the address", a.Reason)
	}

	// Approved, the send is answered once (the script is re-run and the yes
	// covers it) and is an effect.
	sc := loadSim(t, "taint.yaml")
	sc.Answers.Approvals = map[string]scenario.ApprovalAnswers{"sendMail": {Repeat: true, Each: []scenario.ApprovalAnswer{{Decision: "approve"}}}}
	sc.Expect = &scenario.Expect{Status: "completed"}
	res = r.one(sc, def, "")
	if res.Status != scenario.StatusCompleted || len(res.Effects) != 1 || len(res.Approvals) != 1 {
		t.Errorf("approved: status %s effects %+v approvals %+v", res.Status, res.Effects, res.Approvals)
	}

	res = r.one(loadSim(t, "taint_trusted.yaml"), def, "")
	if res.Status != scenario.StatusCompleted || !res.Expect.Passed {
		t.Errorf("trusted address: status %s checks %+v", res.Status, failedChecks(res))
	}
	if r.caps.reals() != 0 {
		t.Error("a real handler ran")
	}
}

// 6. An engine effect answers with the receipt it would in production and
// delivers nothing.
func TestSimulate_EffectReceipt(t *testing.T) {
	r := newSimRig(t)
	res := r.one(loadSim(t, "effect.yaml"), simDef("mailer", "mailEffect"), "")
	if res.Status != scenario.StatusCompleted || !res.Expect.Passed {
		t.Fatalf("status %s (%s) answer %q checks %+v", res.Status, res.Failure, res.Answer, failedChecks(res))
	}
	if len(res.Effects) != 1 || !res.Effects[0].Outbox || res.Effects[0].Name != "mailEffect" {
		t.Errorf("effects = %+v", res.Effects)
	}
	if r.deliver.Load() != 0 {
		t.Errorf("Deliver ran %d times", r.deliver.Load())
	}
}

// 7. One run's simulated world is shared by the packs' Simulate functions.
func TestSimulate_SimStateRoundTrip(t *testing.T) {
	r := newSimRig(t)
	res := r.one(loadSim(t, "simstate.yaml"), simDef("invoicing"), "")
	if res.Status != scenario.StatusCompleted || !res.Expect.Passed {
		t.Fatalf("status %s (%s) answer %q checks %+v", res.Status, res.Failure, res.Answer, failedChecks(res))
	}
	if _, ok := res.World["invoice/R-1"]; !ok {
		t.Errorf("world = %v, want the invoice the run created", res.World)
	}
}

// 8. ai() in scripted mode is a gap, because a real one would drink the
// scenario's replies; a scenario can answer it.
func TestSimulate_AIIsAGapUnlessAnswered(t *testing.T) {
	r := newSimRig(t)
	def := Definition{ID: "thinker", Model: "m", Packs: []string{"ai"}}
	res := r.one(loadSim(t, "ai_gap.yaml"), def, "")
	if res.Status != scenario.StatusCompleted || len(res.Gaps) != 1 || res.Gaps[0].Name != "ai" {
		t.Fatalf("status %s gaps %+v", res.Status, res.Gaps)
	}
	if res.Model.Calls != 1 {
		t.Errorf("model calls = %d: ai() used a scripted reply", res.Model.Calls)
	}
	if res.Expect.Passed {
		t.Error("a gap must fail the run's expectations")
	}

	res = r.one(loadSim(t, "ai_answered.yaml"), def, "")
	if res.Status != scenario.StatusCompleted || !res.Expect.Passed || res.Model.Calls != 1 {
		t.Errorf("answered: status %s checks %+v model %+v", res.Status, failedChecks(res), res.Model)
	}
}

// 9. N runs of a scripted scenario are one run.
func TestSimulate_Deterministic(t *testing.T) {
	r := newSimRig(t)
	sc := loadSim(t, "invoice.yaml")
	sc.LLM = []scenario.LLMReply{{Script: `const k = crm.lookup("4711"); const r = createInvoice(k.id, 1);
		answer(r.id + " " + Math.random())`}}
	rep := r.run(sc, simDef("invoicing"), invoicePolicy, 3)
	if len(rep.Runs) != 3 {
		t.Fatalf("runs = %d", len(rep.Runs))
	}
	var seen []string
	for _, run := range rep.Runs {
		run.Duration.WallMs, run.Run = 0, 0
		b, _ := json.Marshal(run)
		seen = append(seen, string(b))
	}
	if seen[0] != seen[1] || seen[1] != seen[2] {
		t.Errorf("runs differ:\n%s\n%s\n%s", seen[0], seen[1], seen[2])
	}
	if !strings.Contains(rep.Runs[0].Answer, "R-1 0.") {
		t.Errorf("answer = %q", rep.Runs[0].Answer)
	}

	seed := int64(99)
	sc.Seed = &seed
	other := r.one(sc, simDef("invoicing"), invoicePolicy)
	if other.Answer == rep.Runs[0].Answer {
		t.Errorf("seed 99 gave the same Math.random as seed 1: %q", other.Answer)
	}
}

// 10. The prompt a simulated agent reads is the one the engine builds.
func TestSimulate_PromptParity(t *testing.T) {
	r := newSimRig(t)
	def := simDef("invoicing", "sendEmail")

	var simPrompt string
	h := simHooks{wrapClient: func(c llm.Client) llm.Client { return &promptTap{Client: c, into: &simPrompt} }}
	sc := loadSim(t, "invoice.yaml")
	rec := simulateRunWith(context.Background(), withSimDefaults(r.opts), SimulationInput{Scenario: sc, Definition: def, Policy: json.RawMessage(invoicePolicy)}, 1, h)
	if rec.Status != scenario.StatusCompleted {
		t.Fatalf("status %s (%s)", rec.Status, rec.Failure)
	}

	// The engine's side: the same builder, with the production env (no
	// simulation, no observer) over memory stores.
	var engPrompt string
	o := r.opts
	o.PhaseTimeout = 5 * time.Minute
	env := loopEnv{
		client:   &promptTap{Client: scenario.NewScriptedLLM([]scenario.LLMReply{{Text: "hi"}}), into: &engPrompt},
		sessions: agentloopmem.NewSessionStore(nil), steps: agentloopmem.NewStepStore(),
		calls: sandbox.NewMemoryCallCache(), grants: sandbox.NewMemoryGrants(),
		history: memHistory{},
		rules:   func(context.Context) (tenantPolicy, error) { return tenantPolicy{}, nil },
		stage:   &effectStage{},
	}
	env.sessions.(*agentloopmem.SessionStore).Put(agentloop.Session{ID: "e", Model: def.Model, SystemPrompt: def.SystemPrompt})
	l := buildLoop(&o, Agent{ID: "e"}, def, env)
	if _, err := l.Step(context.Background(), agentloop.StepRequest{SessionID: "e", Message: "hello"}); err != nil {
		t.Fatal(err)
	}
	if simPrompt == "" || simPrompt != engPrompt {
		t.Errorf("system prompts differ (sim %d bytes, engine %d bytes)", len(simPrompt), len(engPrompt))
	}
	for _, want := range []string{"createInvoice", "mailEffect", "You help."} {
		if !strings.Contains(simPrompt, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
}

type promptTap struct {
	llm.Client
	into *string
}

func (p *promptTap) Complete(ctx context.Context, req llm.CompletionRequest) (llm.CompletionResponse, error) {
	if *p.into == "" && len(req.Messages) > 0 {
		*p.into = req.Messages[0].Content
	}
	return p.Client.Complete(ctx, req)
}

func (p *promptTap) Stream(ctx context.Context, req llm.CompletionRequest, f func(string)) (llm.CompletionResponse, error) {
	if *p.into == "" && len(req.Messages) > 0 {
		*p.into = req.Messages[0].Content
	}
	return p.Client.Stream(ctx, req, f)
}

// 11. The report's JSON is a contract: a golden file, rewritten on purpose.
func TestSimulate_ReportGolden(t *testing.T) {
	r := newSimRig(t)
	rep := r.run(loadSim(t, "invoice.yaml"), simDef("invoicing", "sendEmail"), invoicePolicy, 1)
	for i := range rep.Runs {
		rep.Runs[i].Duration.WallMs = 0
	}
	got, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "simulate", "report.golden.json")
	if *updateSim {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden (run with -update to create): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("report changed; if intended, rerun with -update\n--- got ---\n%s", got)
	}
}

// A key that names no function is a typo, and says what the sandbox offers.
func TestSimulate_TypoInFunctionsFailsTheRun(t *testing.T) {
	r := newSimRig(t)
	sc := loadSim(t, "invoice.yaml")
	sc.Functions["crm.lookp"] = scenario.FuncAnswer{Answer: scenario.Answer{Returns: json.RawMessage(`1`)}}
	sc.Answers.Approvals["createInvoce"] = sc.Answers.Approvals["createInvoice"]
	res := r.one(sc, simDef("invoicing", "sendEmail"), invoicePolicy)
	if res.Expect.Passed {
		t.Fatal("a typo passed")
	}
	var detail string
	for _, c := range failedChecks(res) {
		if c.Check == "scenario" {
			detail = c.Detail
		}
	}
	if !strings.Contains(detail, "createInvoce") || !strings.Contains(detail, "crm.lookp") || !strings.Contains(detail, "crm.lookup") {
		t.Errorf("detail = %q", detail)
	}
	if len(res.Unused) == 0 {
		t.Error("the unused answers are not in the report")
	}
}

// Sensitive calls leave no arguments or results in the report; a large result
// is clipped; the Redactor has the last word over everything else.
func TestSimulate_ReportHygiene(t *testing.T) {
	r := newSimRig(t)
	r.caps.add("vault", sandbox.FuncSpec{Name: "vault", Class: sandbox.Read, Sensitive: true, NoSimulation: "secrets are the world's own"})
	r.caps.add("bulk", sandbox.FuncSpec{Name: "bulk", Class: sandbox.Read, NoSimulation: "data"})
	r.opts.Redactor = redact.FromSecrets(map[string]string{"PW": "hunter2"})
	big := strings.Repeat("x", 20<<10)
	bigJSON, _ := json.Marshal(big)
	sc := &scenario.Scenario{
		Name: "hygiene", Agent: "h", Input: json.RawMessage(`"go"`),
		LLM: []scenario.LLMReply{{Script: `const s = vault("name"); const b = bulk("a"); const n = bulk("b"); answer("got " + s.length + " " + n)`}},
		Functions: map[string]scenario.FuncAnswer{
			"vault": {Answer: scenario.Answer{Returns: json.RawMessage(`"the-vault-value"`)}},
			"bulk": {Sequence: []scenario.Answer{
				{Returns: bigJSON},
				{Returns: json.RawMessage(`"password is hunter2"`)},
			}},
		},
	}
	def := Definition{ID: "h", Model: "m", Packs: []string{"vault", "bulk"}}
	res := r.one(sc, def, "")
	if res.Status != scenario.StatusCompleted {
		t.Fatalf("status %s (%s)", res.Status, res.Failure)
	}
	v := callNamed(res, "vault")
	if v == nil || len(v.Args) != 0 || len(v.Result) != 0 {
		t.Errorf("sensitive call = %+v: args and result must be absent", v)
	}
	var clipped bool
	for _, c := range res.Calls {
		if c.Name == "bulk" && c.ResultTruncated {
			clipped = true
			if len(c.Result) > reportClip+64 {
				t.Errorf("clipped result is %d bytes", len(c.Result))
			}
		}
	}
	if !clipped {
		t.Error("the 20 KB result was not clipped")
	}
	b, _ := json.Marshal(res)
	if bytes.Contains(b, []byte("hunter2")) || bytes.Contains(b, []byte("the-vault-value")) {
		t.Errorf("a secret reached the report (%d bytes)", len(b))
	}
}

// Followups continue the same session, and an exhausted model fails the run
// with its reason instead of looping.
func TestSimulate_FollowupsAndExhaustedModel(t *testing.T) {
	r := newSimRig(t)
	sc := &scenario.Scenario{
		Name: "f", Agent: "m", Input: json.RawMessage(`"one"`), Followups: []string{"two"},
		LLM: []scenario.LLMReply{{Script: `answer("first")`}, {Script: `answer("second")`}},
	}
	def := Definition{ID: "m", Model: "m"}
	res := r.one(sc, def, "")
	if res.Status != scenario.StatusCompleted || res.Answer != "second" || res.Model.Calls != 2 {
		t.Errorf("status %s answer %q model %+v", res.Status, res.Answer, res.Model)
	}
	sc.LLM = sc.LLM[:1]
	res = r.one(sc, def, "")
	if res.Status != scenario.StatusFailed || !strings.Contains(res.Failure, "no more replies") {
		t.Errorf("status %s failure %q", res.Status, res.Failure)
	}
}

// Bad input is an error, not a report.
func TestSimulate_RefusesWhatCannotRun(t *testing.T) {
	r := newSimRig(t)
	_, err := Simulate(context.Background(), r.opts, SimulationInput{Scenario: &scenario.Scenario{}, Definition: Definition{}})
	if err == nil {
		t.Error("an invalid scenario ran")
	}
	sc := loadSim(t, "ai_gap.yaml")
	_, err = Simulate(context.Background(), r.opts, SimulationInput{Scenario: sc, Policy: json.RawMessage(`{`)})
	if err == nil || errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want a policy error", err)
	}
}

// A pack name nobody provides is refused up front: the engine would ignore it
// and the typo would show up only as gaps.
func TestSimulate_UnknownPackIsRefused(t *testing.T) {
	sc, err := scenario.Parse([]byte("name: typo\nagent: m\ninput: go\nllm:\n  - text: hi\n"))
	if err != nil {
		t.Fatal(err)
	}
	cp, _ := fakellm.CountingPack("known", sandbox.Read)
	o := Options{Capabilities: map[string]agentloop.Capability{"known": cp}}
	for _, packs := range [][]string{{"fecth"}, {"known", "fetch", "fecth"}} {
		_, err = Simulate(context.Background(), o, SimulationInput{Scenario: sc, Definition: Definition{ID: "m", Model: "m", Packs: packs}})
		if !errors.Is(err, ErrUnknownPack) || !strings.Contains(err.Error(), `"fecth"`) || !strings.Contains(err.Error(), "known") {
			t.Errorf("packs %v: err = %v", packs, err)
		}
	}
	if _, err = Simulate(context.Background(), o, SimulationInput{Scenario: sc, Definition: Definition{ID: "m", Model: "m", Packs: []string{"known", "fetch"}}}); err != nil {
		t.Errorf("known packs refused: %v", err)
	}
}
