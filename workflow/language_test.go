package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// upper is a language whose words are JavaScript's in capitals. It shows that
// a script goes through the language and not around it: the engine's own
// JavaScript could not run it, nor could any check of it.
type upper struct{ runs *int }

func (upper) js(code string) string {
	return strings.NewReplacer("STAGE", "stage", "AGENT", "agent", "WHEN", "when", "RETURN", "return").Replace(code)
}
func (u upper) Check(code string, agents map[string]bool) error {
	return javaScript{}.Check(u.js(code), agents)
}
func (u upper) Signals(code string) ([]string, error) { return javaScript{}.Signals(u.js(code)) }
func (u upper) Program(code string) string            { return "PROGRAM\n" + code }
func (u upper) Scripts() agentloop.Language           { return upperScripts{u} }

type upperScripts struct{ u upper }

func (upperScripts) Name() string                  { return "Upper" }
func (upperScripts) Protocol(bool) string          { return "" }
func (upperScripts) API(*sandbox.Sandbox) string   { return "" }
func (upperScripts) Extract(string) (string, bool) { panic("no model is asked") }
func (upperScripts) Shape(json.RawMessage) string  { return "" }
func (s upperScripts) Run(ctx context.Context, sb *sandbox.Sandbox, script string, state json.RawMessage, _ int) (string, json.RawMessage, error) {
	*s.u.runs++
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
	runs := 0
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
	if b := rep.Runs[0].Branches; len(b) != 1 || b[0].Label != "named" || !b[0].Value {
		t.Errorf("branches %+v", b)
	}
	if runs != 2 { // it waits once for the agent, then runs again from the top
		t.Errorf("%d runs", runs)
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

// There is no column for the language yet, so a stored script would be run as
// JavaScript by the next worker.
func TestOtherLanguagesAreNotStoredOrDrawn(t *testing.T) {
	def := Definition{ID: "w", Kind: KindWorkflow, Language: "python", Code: `return 1;`}
	if err := CheckDefinition(def); err == nil || !strings.Contains(err.Error(), "only be simulated") {
		t.Errorf("check: %v", err)
	}
	if _, err := DiagramOf(Options{}, def, nil); !errors.Is(err, ErrInvalidDefinition) {
		t.Errorf("diagram: %v", err)
	}
	if _, err := BlueprintOf(Options{}, def, nil); !errors.Is(err, ErrInvalidDefinition) {
		t.Errorf("blueprint: %v", err)
	}
	def.Language = LanguageJavaScript
	if err := CheckDefinition(def); err != nil {
		t.Errorf("javascript by name: %v", err)
	}
}
