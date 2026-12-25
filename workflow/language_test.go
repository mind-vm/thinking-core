package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/diagram"
	"github.com/mind-vm/thinking-core/workflow/mutant"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// upper is a language whose words are JavaScript's in capitals. It shows that
// a script goes through the language and not around it: the engine's own
// JavaScript could not run it, nor could any check of it.
type upper struct{ runs *atomic.Int32 }

func (upper) js(code string) string {
	return strings.NewReplacer("STAGE", "stage", "AGENT", "agent", "WHEN", "when", "SIGNAL", "signal", "RETURN", "return").Replace(code)
}
func (u upper) Check(code string, agents map[string]bool) error {
	return javaScript{}.Check(u.js(code), agents)
}
func (u upper) Signals(code string) ([]string, error) { return javaScript{}.Signals(u.js(code)) }
func (u upper) Diagram(code string, o diagram.Options) (*diagram.Graph, error) {
	return javaScript{}.Diagram(u.js(code), o)
}
func (u upper) Mutants(code string, effects []string) []mutant.Mutant {
	var edits []mutant.Edit
	if i := strings.Index(code, " > "); i >= 0 {
		e, _ := mutant.Shift("big", ">", i+1)
		edits = append(edits, e)
	}
	return mutant.Apply(code, edits)
}
func (upper) Catalog(c Catalog) string      { return "SHOUT. " + c.Agents[0].Name }
func (u upper) Program(code string) string  { return "PROGRAM\n" + code }
func (u upper) Scripts() agentloop.Language { return upperScripts{u} }

type upperScripts struct{ u upper }

func (upperScripts) Name() string                  { return "Upper" }
func (upperScripts) Protocol(bool) string          { return "" }
func (upperScripts) API(*sandbox.Sandbox) string   { return "" }
func (upperScripts) Extract(string) (string, bool) { panic("no model is asked") }
func (upperScripts) Shape(json.RawMessage) string  { return "" }
func (s upperScripts) Run(ctx context.Context, sb *sandbox.Sandbox, script string, state json.RawMessage, _ int) (string, json.RawMessage, error) {
	s.u.runs.Add(1) // from several workers
	code, ok := strings.CutPrefix(script, "PROGRAM\n")
	if !ok {
		return "", nil, errors.New("not the program of the language")
	}
	return sb.ExecuteTurnContext(ctx, wrapWorkflow(s.u.js(code)), state)
}

func TestSimulateInAnotherLanguage(t *testing.T) {
	sc, err := scenario.Parse([]byte(`
name: upper
workflow: w
input: { who: Ada }
agents: { greet: { returns: "Hello Ada" } }
expect: { status: completed, stages: [one], output: "Hello Ada" }
`))
	if err != nil {
		t.Fatal(err)
	}
	var runs atomic.Int32
	o := Options{Languages: map[string]Language{"upper": upper{&runs}}}
	def := Definition{ID: "w", Kind: KindWorkflow, Language: "upper", Agents: map[string]int{"greet": 1},
		Code: `STAGE("one"); WHEN("named", input.who); RETURN AGENT("greet", { who: input.who });`}
	rep, err := Simulate(context.Background(), o, SimulationInput{Scenario: sc, Definition: def, Runs: 1})
	if err != nil {
		t.Fatal(err)
	}
	if r := rep.Runs[0]; r.Expect == nil || !r.Expect.Passed {
		t.Errorf("%+v %+v", r, r.Expect)
	}
	if b := rep.Runs[0].Branches; len(b) != 1 || b[0].Label != "named" || !b[0].Value || b[0].Line != 1 {
		t.Errorf("branches %+v", b)
	}
	if runs.Load() != 2 { // it waits once for the agent, then runs again from the top
		t.Errorf("%d runs", runs.Load())
	}

	def.Code = `RETURN AGENT("nobody");`
	if _, err := Simulate(context.Background(), o, SimulationInput{Scenario: sc, Definition: def}); !errors.Is(err, ErrInvalidDefinition) || !strings.Contains(err.Error(), "nobody") {
		t.Errorf("the check of the language is not asked: %v", err)
	}
	def.Language = "klingon"
	if _, err := Simulate(context.Background(), o, SimulationInput{Scenario: sc, Definition: def}); !errors.Is(err, ErrInvalidDefinition) || !strings.Contains(err.Error(), "it knows: javascript, upper") {
		t.Errorf("an unknown language: %v", err)
	}
}

func TestOtherLanguagesAreNotEdited(t *testing.T) {
	var runs atomic.Int32
	o := Options{Languages: map[string]Language{"upper": upper{&runs}}}
	def := Definition{ID: "w", Kind: KindWorkflow, Language: "upper", Code: `RETURN 1;`}
	if err := CheckDefinitionWith(o, def); err != nil {
		t.Errorf("check: %v", err)
	}
	if err := CheckDefinition(def); err == nil || !strings.Contains(err.Error(), "it knows: javascript") {
		t.Errorf("check without the language: %v", err)
	}
	if g, err := DiagramOf(o, def, nil); err != nil || len(g.Nodes) != 1 {
		t.Errorf("diagram: %v %v", g, err)
	}
	if _, err := DiagramOf(Options{}, def, nil); !errors.Is(err, ErrInvalidDefinition) {
		t.Errorf("diagram without the language: %v", err)
	}
	if _, err := BlueprintOf(o, def, nil); !errors.Is(err, ErrInvalidDefinition) {
		t.Errorf("blueprint: %v", err)
	}
	def.Language = LanguageJavaScript
	def.Code = `return 1;`
	if err := CheckDefinition(def); err != nil {
		t.Errorf("javascript by name: %v", err)
	}
}

// The check of a proposal asks the language for the copies it runs.
func TestProposalInAnotherLanguage(t *testing.T) {
	var runs atomic.Int32
	o := Options{Languages: map[string]Language{"upper": upper{&runs}}}
	def := Definition{ID: "wf", Kind: KindWorkflow, Language: "upper", Agents: map[string]int{"klassifizieren": 1},
		Code: `const k = AGENT("klassifizieren", {}); if (WHEN("big", k.n > 10)) RETURN { s: "gross" }; RETURN { s: "klein" };`}
	in := CheckInput{Definition: def, Agents: checkAgents(), Criteria: checkCriteria, Scenarios: fullSet(t)}
	pc, err := CheckProposal(context.Background(), o, in)
	if err != nil || pc.Status != CheckReady || len(pc.Mutants) != 1 || pc.Mutants[0].KilledBy != "grenze" {
		t.Errorf("%+v %v", pc, err)
	}
	in.Scenarios = []*scenario.Scenario{in.Scenarios[0], checkScenario(t, "klein", 5, "klein", "K2")}
	if pc, err = CheckProposal(context.Background(), o, in); err != nil || pc.Status != CheckBlocked || pc.Mutants[0].Outcome != MutantSurvived {
		t.Errorf("%+v %v", pc, err)
	}
	if _, err := CheckProposal(context.Background(), Options{}, in); !errors.Is(err, ErrInvalidDefinition) {
		t.Errorf("without the language: %v", err)
	}
}

// A draft is in the language the host chose. The assistant learns it from its
// prompt, the catalog and the case, and a person sees that it changed.
func TestAuthoringLanguage(t *testing.T) {
	var runs atomic.Int32
	langs := map[string]Language{"upper": upper{&runs}}
	if _, err := New(Options{Pool: newRig(t, nil).pool, Authoring: &Authoring{Language: "klingon"}, Languages: langs}); err == nil || !strings.Contains(err.Error(), "Authoring.Language") {
		t.Errorf("an unknown language: %v", err)
	}
	r := newRig(t, func(opt *Options) {
		opt.Languages = langs
		opt.Authoring = &Authoring{Language: "upper"}
	})
	if p := buildPack(t, r.eng, PackAuthor); !strings.Contains(p.Prompt, "Draft.code is written in upper") {
		t.Error("the prompt does not name the language")
	}
	if d, err := r.eng.parseDraft(json.RawMessage(`{"kind":"workflow","code":"x"}`)); err != nil || d.Language != "upper" {
		t.Errorf("draft %q %v", d.Language, err)
	}
	if d, err := r.eng.parseDraft(json.RawMessage(`{"kind":"workflow","code":"x","language":"javascript"}`)); err != nil || d.Language != LanguageJavaScript {
		t.Errorf("draft %q %v", d.Language, err)
	}
	fields, _ := compareDefinitions(&Definition{}, Definition{Language: "upper"}, nil)
	if len(fields) != 1 || fields[0] != (FieldChange{Field: "language", Was: "javascript", Now: "upper"}) {
		t.Errorf("review %+v", fields)
	}
	if fields, _ := compareDefinitions(&Definition{}, Definition{Language: LanguageJavaScript}, nil); len(fields) != 0 {
		t.Errorf("the same language by its other name: %+v", fields)
	}
}

func TestPublishInAnotherLanguage(t *testing.T) {
	ctx := context.Background()
	var runs atomic.Int32
	r := newRig(t, func(opt *Options) {
		opt.Languages = map[string]Language{"upper": upper{&runs}}
	})
	put := func(language, code string) Definition {
		t.Helper()
		d, err := r.eng.PutDefinition(ctx, r.tenant.ID, Definition{ID: "w", Kind: KindWorkflow, Language: language, Code: code})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	code := `STAGE("one"); const p = SIGNAL("go"); RETURN { n: p.n, v: 1 };`
	put("upper", code)
	put("upper", strings.Replace(code, "v: 1", "v: 2", 1))
	put(LanguageJavaScript, `stage("one"); const p = signal("go"); return { n: p.n, v: 3 };`)
	for v, want := range map[int]string{1: "upper", 2: "upper", 3: ""} {
		d, err := r.eng.GetDefinition(ctx, r.tenant.ID, "w", v)
		if err != nil || d.Language != want || len(d.Signals) != 1 {
			t.Errorf("version %d: %q %v %v", v, d.Language, d.Signals, err)
		}
	}
	for language, want := range map[string]string{"upper": "nobody", "klingon": "it knows: javascript, upper"} {
		if _, err := r.eng.PutDefinition(ctx, r.tenant.ID, Definition{ID: "x", Kind: KindWorkflow, Language: language, Code: `AGENT("nobody");`}); !errors.Is(err, ErrInvalidDefinition) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", language, err)
		}
	}

	// A worker that does not know the language leaves the instance alone.
	var ids []string
	for range 2 {
		ids = append(ids, r.startInstanceOf("w", 1).ID)
	}
	other := newEngine(t, r.pool, r.llm, nil)
	if err := other.StartWorker(ctx); err != nil {
		t.Fatal(err)
	}
	snoozed := func() bool {
		var n int
		if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM river_job WHERE kind = 'agent_phase' AND state = 'scheduled'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 2
	}
	eventually(t, "the jobs to wait for another worker", wait, snoozed)
	if err := other.StopAndCancel(ctx); err != nil {
		t.Fatal(err)
	}
	if a := r.agent(ids[0]); a.Status == StatusFailed || runs.Load() != 0 {
		t.Fatalf("%s, %d runs", a.Status, runs.Load())
	}
	if _, err := r.pool.Exec(ctx, `UPDATE river_job SET scheduled_at = now() WHERE state = 'scheduled'`); err != nil {
		t.Fatal(err)
	}
	r.run()
	for _, id := range ids {
		r.waitStatus(id, StatusWaiting, wait)
	}

	// An instance moves to another version of its language, never to another
	// language.
	for to, want := range map[int]string{3: MigrationSkipped, 2: MigrationMigratable} {
		res, err := r.eng.MigrateInstances(ctx, r.tenant.ID, MigrationSpec{Definition: "w", From: 1, To: to, Instances: ids[:1], DryRun: true, By: Actor{Name: "ops", Admin: true}})
		if err != nil {
			t.Fatal(err)
		}
		if got := res[0]; string(got.Outcome) != want {
			t.Errorf("to version %d: %+v", to, got)
		}
	}
	if _, err := r.eng.MigrateInstances(ctx, r.tenant.ID, MigrationSpec{Definition: "w", From: 1, To: 2, Instances: ids[:1], By: Actor{Name: "ops", Admin: true}}); err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		if _, err := r.eng.Signal(ctx, r.tenant.ID, SignalSpec{InstanceID: id, Name: "go", Payload: json.RawMessage(`{"n": 7}`)}); err != nil {
			t.Fatal(err)
		}
		a := r.waitStatus(id, StatusCompleted, wait)
		if want := []string{`{"n":7,"v":2}`, `{"n":7,"v":1}`}[i]; a.Output == nil || *a.Output != want {
			t.Errorf("instance %d: %v", i, a.Output)
		}
	}
}
