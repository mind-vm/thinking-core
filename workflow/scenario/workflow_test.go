package scenario

import (
	"strings"
	"testing"
)

const wfHead = "name: w\nworkflow: flow\n"

func TestWorkflowScenarioParses(t *testing.T) {
	s, err := Parse([]byte(wfHead + "input: { a: [1, 2], b: null }\nexpect:\n  stages: [a, b]\n  output: { x: 1 }\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	if !s.IsWorkflow() || string(s.Input) != `{"a":[1,2],"b":null}` || len(s.Expect.Stages) != 2 {
		t.Errorf("scenario = %+v", s)
	}
	// null is a value for a workflow: it must survive being stored.
	s, err = Parse([]byte(wfHead + "input: null\n"))
	if err != nil || s.Validate() != nil || string(s.Input) != "null" {
		t.Fatalf("null input: %v %v %s", err, s.Validate(), s.Input)
	}
}

func TestWorkflowScenarioRefusals(t *testing.T) {
	for name, tc := range map[string]struct{ yaml, want string }{
		"wf. key":          {wfHead + "input: 1\nfunctions:\n  wf.stage: { returns: null }\n", "functions.wf.stage"},
		"both":             {wfHead + "agent: a\ninput: 1\n", "exclusive"},
		"workflow and def": {wfHead + "definition: { kind: workflow, code: 'return 1;' }\ninput: 1\n", "exclusive"},
		"llm":              {wfHead + "input: 1\nllm:\n  - text: hi\n", "never calls a model"},
		"followups":        {wfHead + "input: 1\nfollowups: [x]\n", "no messages"},
		"no input":         {wfHead, "input: is required"},
		"agent non-string": {"name: a\nagent: x\ninput: { a: 1 }\nllm:\n  - text: hi\n", "non-empty string"},
		"stages on agent":  {"name: a\nagent: x\ninput: hi\nllm:\n  - text: hi\nexpect:\n  stages: [a]\n", "workflow's"},
		"inline wf llm":    {"name: a\ndefinition: { kind: workflow, code: 'return 1;' }\ninput: 1\nllm:\n  - text: hi\n", "never calls a model"},
	} {
		s, err := Parse([]byte(tc.yaml))
		if err == nil {
			err = s.Validate()
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestEvaluateStagesAndOutput(t *testing.T) {
	r := &Result{Status: StatusCompleted, Stages: []string{"a", "b"}, Output: []byte(`{"x":1,"y":2}`)}
	ok := func(e *Expect) bool { return Evaluate(e, r).Passed }
	if !ok(&Expect{Stages: []string{"a", "b"}, Output: []byte(`{"x":1}`)}) {
		t.Error("exact stages and a subset output must pass")
	}
	for _, e := range []*Expect{
		{Stages: []string{"b", "a"}}, {Stages: []string{"a"}}, {Stages: []string{}},
		{Output: []byte(`{"x":2}`)},
	} {
		if ok(e) {
			t.Errorf("%+v passed", e)
		}
	}
}
