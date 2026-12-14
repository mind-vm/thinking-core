package scenario

import (
	"strings"
	"testing"
)

const agentsHead = "name: x\nworkflow: w\ninput: null\n"

func TestAgents_ParseAndValidate(t *testing.T) {
	good, err := Parse([]byte(agentsHead + `agents:
  a: { returns: { total: 1 } }
  b: { error: boom }
  c: { llm: [ { script: 'answer("x")' } ] }
expect:
  agents: [ { name: a, count: 1, status: completed } ]
  waiting_for: { kind: approval, agent: c }
`))
	if err != nil {
		t.Fatal(err)
	}
	if err := good.Validate(); err != nil {
		t.Fatalf("a good scenario: %v", err)
	}

	for name, tc := range map[string]struct{ doc, want string }{
		"empty entry":   {agentsHead + "agents:\n  a: {}\n", "agents.a: needs one of returns, error, llm or sequence"},
		"two forms":     {agentsHead + "agents:\n  a: { returns: 1, error: x }\n", "agents.a: returns, error, llm and sequence are exclusive"},
		"bad reply":     {agentsHead + "agents:\n  a: { llm: [ {} ] }\n", "agents.a.llm[0]: needs script or text"},
		"bad status":    {agentsHead + "expect:\n  agents: [ { name: a, status: exploded } ]\n", "expect.agents[0].status"},
		"no name":       {agentsHead + "expect:\n  agents: [ { count: 1 } ]\n", "expect.agents[0]: needs an agent name"},
		"for an agent":  {"name: x\nagent: a\ninput: hi\nllm: [ { text: y } ]\nagents:\n  b: { returns: 1 }\n", "a workflow"},
		"expect agents": {"name: x\nagent: a\ninput: hi\nllm: [ { text: y } ]\nexpect:\n  agents: [ { name: b } ]\n", "a workflow's"},
	} {
		sc, err := Parse([]byte(tc.doc))
		if err != nil {
			t.Errorf("%s: parse: %v", name, err)
			continue
		}
		if err := sc.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: validate = %v, want it to contain %q", name, err, tc.want)
		}
	}
	if _, err := Parse([]byte(agentsHead + "agents:\n  a: { retruns: 1 }\n")); err == nil || !strings.Contains(err.Error(), "agents.a.retruns") {
		t.Errorf("an unknown field: %v", err)
	}
}

func TestAgents_ExpectCountsByNameAndStatus(t *testing.T) {
	one, zero := 1, 0
	r := &Result{Status: StatusCompleted, Agents: []AgentEntry{
		{Name: "a", Status: StatusCompleted}, {Name: "a", Status: StatusFailed}, {Name: "b", Status: StatusFailed},
	}}
	for name, tc := range map[string]struct {
		e  AgentExpect
		ok bool
	}{
		"at least one":     {AgentExpect{Name: "a"}, true},
		"none named":       {AgentExpect{Name: "c"}, false},
		"exact two":        {AgentExpect{Name: "a", Count: ptr(2)}, true},
		"exact one failed": {AgentExpect{Name: "a", Status: StatusFailed, Count: &one}, true},
		"none completed b": {AgentExpect{Name: "b", Status: StatusCompleted, Count: &zero}, true},
		"wrong status":     {AgentExpect{Name: "b", Status: StatusCompleted}, false},
	} {
		got := Evaluate(&Expect{Agents: []AgentExpect{tc.e}, AllowGaps: true}, r)
		if got.Passed != tc.ok {
			t.Errorf("%s: passed %v, want %v: %+v", name, got.Passed, tc.ok, got.Checks)
		}
	}
	w := &Result{Status: StatusWaiting, WaitingFor: &WaitingForInfo{Kind: "approval", Call: "pay", Agent: "c"}}
	if !Evaluate(&Expect{WaitingFor: &WaitingFor{Kind: "approval", Agent: "c"}}, w).Passed {
		t.Error("waiting in agent c should match")
	}
	if Evaluate(&Expect{WaitingFor: &WaitingFor{Kind: "approval", Agent: "d"}}, w).Passed {
		t.Error("waiting in agent d should not match")
	}
}

func ptr(n int) *int { return &n }
