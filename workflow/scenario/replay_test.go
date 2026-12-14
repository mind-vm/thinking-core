package scenario

import (
	"strings"
	"testing"
)

func replayParse(t *testing.T, y string) (*Scenario, error) {
	t.Helper()
	sc, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return sc, sc.Validate()
}

const replayBase = "name: r\nworkflow: wf\nreplay: {}\n"

func TestValidate_ReplayAcceptsTheMinimalWorkflowScenario(t *testing.T) {
	sc, err := replayParse(t, replayBase+"functions:\n  x: {returns: 1}\n")
	if err != nil {
		t.Fatal(err)
	}
	if sc.Replay == nil {
		t.Fatal("replay: {} must parse to a non-nil block")
	}
}

func TestValidate_ReplayRefusals(t *testing.T) {
	cases := map[string]struct{ yaml, want string }{
		"agent":    {"name: r\nagent: a\nreplay: {}\ninput: hi\n", "agent's calls follow"},
		"shadow":   {replayBase + "shadow: {}\n", "exclusive"},
		"input":    {replayBase + "input: 1\n", "input"},
		"origin":   {replayBase + "origin: webhook\n", "origin"},
		"state":    {replayBase + "state: {a: 1}\n", "state"},
		"start":    {replayBase + "start: 2026-03-02T09:00:00Z\n", "start"},
		"seed":     {replayBase + "seed: 1\n", "seed"},
		"signals":  {replayBase + "signals: [{name: s}]\n", "signals"},
		"agents":   {replayBase + "agents: {a: {returns: x}}\n", "agents"},
		"approval": {replayBase + "answers: {approvals: {f: approve}}\n", "answers"},
		"ask":      {replayBase + "answers: {ask: [x]}\n", "answers"},
		"llm":      {replayBase + "llm: [{text: x}]\n", "llm"},
		"real":     {replayBase + "model: real\n", "model"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := replayParse(t, c.yaml)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want it to mention %q", err, c.want)
			}
		})
	}
}

func TestValidate_AgentSequenceIsOneOfTheForms(t *testing.T) {
	const wf = "name: s\nworkflow: wf\ninput: null\n"
	if _, err := replayParse(t, wf+"agents:\n  a: {sequence: [{returns: x}, {error: boom}]}\n"); err != nil {
		t.Fatal(err)
	}
	_, err := replayParse(t, wf+"agents:\n  a: {returns: x, sequence: [{returns: y}]}\n")
	if err == nil || !strings.Contains(err.Error(), "exclusive") {
		t.Fatalf("err = %v, want exclusive", err)
	}
	_, err = replayParse(t, wf+"agents:\n  a: {sequence: [{}]}\n")
	if err == nil || !strings.Contains(err.Error(), "sequence[0]") {
		t.Fatalf("err = %v, want sequence[0]", err)
	}
}

func TestValidate_EmptyAgentSequenceIsRefused(t *testing.T) {
	_, err := replayParse(t, "name: s\nworkflow: wf\ninput: null\nagents:\n  a: {sequence: []}\n")
	if err == nil || !strings.Contains(err.Error(), "every spawn would be a gap") {
		t.Fatalf("err = %v", err)
	}
}
