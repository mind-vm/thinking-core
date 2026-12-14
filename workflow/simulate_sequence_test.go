package workflow

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

func seqScenario(t *testing.T, yaml string) *scenario.Scenario {
	t.Helper()
	sc, err := scenario.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return sc
}

// A signal makes the script run again from the top after its wait; the
// agents it started before must keep their answers and not take the next ones.
const seqAfterWait = `
name: seq
definition:
  id: seqwf
  kind: workflow
  agents: [thinker]
  code: |
    const a = agent("thinker", "one");
    const b = agent("thinker", "two");
    signal("go");
    return { a, b };
input: null
signals:
  - { name: go, at: 1h }
agents:
  thinker:
    sequence: [ { returns: first }, { returns: second } ]
expect:
  status: completed
  output: { a: first, b: second }
`

func TestSimulateAgents_SequenceIsConsumedOncePerSpawnAcrossAWait(t *testing.T) {
	r := newSimRig(t)
	res := r.workflowWith(seqScenario(t, seqAfterWait), childDefs())
	if res.Status != scenario.StatusCompleted || !res.Expect.Passed {
		t.Fatalf("status %s failure %q checks %+v output %s", res.Status, res.Failure, res.Expect, res.Output)
	}
	if len(res.Unused) != 0 || len(res.Gaps) != 0 {
		t.Errorf("unused %v gaps %+v", res.Unused, res.Gaps)
	}
}

func TestSimulateAgents_SequencePastTheEndIsAGapAndLeftOversAreUnused(t *testing.T) {
	r := newSimRig(t)
	sc := seqScenario(t, strings.Replace(seqAfterWait, "{ returns: first }, { returns: second }", "{ returns: first }", 1))
	sc.Expect = nil
	res := r.workflowWith(sc, childDefs())
	if len(res.Gaps) != 1 || res.Gaps[0].Name != "agent:thinker" {
		t.Fatalf("gaps = %+v", res.Gaps)
	}

	sc = seqScenario(t, strings.Replace(seqAfterWait, "{ returns: second }", "{ returns: second }, { error: boom }", 1))
	sc.Expect = nil
	res = r.workflowWith(sc, childDefs())
	if len(res.Unused) != 1 || res.Unused[0] != "agents.thinker.sequence[2]" {
		t.Fatalf("unused = %v", res.Unused)
	}
}

func TestSimulateAgents_SequenceErrorFailsThatChildOnly(t *testing.T) {
	r := newSimRig(t)
	sc := seqScenario(t, strings.Replace(strings.Replace(seqAfterWait, "{ returns: first }", "{ error: boom }", 1),
		`const a = agent("thinker", "one");`, `let a; try { a = agent("thinker", "one"); } catch (e) { a = e.message; }`, 1))
	sc.Expect = nil
	res := r.workflowWith(sc, childDefs())
	if res.Status != scenario.StatusCompleted || !strings.Contains(string(res.Output), "boom") || !strings.Contains(string(res.Output), "second") {
		t.Fatalf("status %s failure %q output %s", res.Status, res.Failure, res.Output)
	}
}

func TestSimulate_RefusesAReplayScenario(t *testing.T) {
	r := newSimRig(t)
	sc := seqScenario(t, "name: rp\nreplay: {}\ndefinition:\n  id: x\n  kind: workflow\n  code: return 1;\n")
	_, err := Simulate(context.Background(), r.opts, SimulationInput{Scenario: sc, Definition: draftOf(t, sc)})
	if err == nil || !strings.Contains(err.Error(), ErrReplayScenario.Error()) || !strings.Contains(err.Error(), "/v1/replays") || !strings.Contains(err.Error(), "workflow replay") {
		t.Fatalf("err = %v", err)
	}
}

// A replay needs an ended instance's record, which neither the simulator's
// route nor the shadow run's can supply; each refuses it and says where to go.
func TestReplayScenarioIsRefusedByTheOtherRoutes(t *testing.T) {
	const replay = "name: rp\nworkflow: wf\nreplay: {}\n"
	s := newSimAPI(t, nil)
	_, err := s.eng.StartSimulation(context.Background(), s.tenant.ID, s.actor, SimulationRequest{Scenario: seqScenario(t, replay)})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "/v1/replays") || !strings.Contains(err.Error(), "workflow replay") {
		t.Fatalf("StartSimulation err = %v", err)
	}
	sh := newShadowAPI(t, nil)
	_, err = sh.eng.StartShadowRun(context.Background(), sh.tenant.ID, sh.shadowActor(), ShadowRequest{Scenario: seqScenario(t, replay), Instances: []string{"x"}})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "/v1/replays") || !strings.Contains(err.Error(), "workflow replay") {
		t.Fatalf("StartShadowRun err = %v", err)
	}
}

// Two children of one name started together are answered in the order the
// workflow started them, and a wait that lists them again (a second all()
// over the same handles after a signal re-ran the script) takes nothing more.
func TestSimulateAgents_SequenceFollowsSpawnOrderForParallelChildren(t *testing.T) {
	r := newSimRig(t)
	sc := seqScenario(t, `
name: par
definition:
  id: parwf
  kind: workflow
  agents: [thinker]
  code: |
    const r = all([() => agent("thinker", "one"), () => agent("thinker", "two")]);
    signal("go");
    const s = all([() => agent("thinker", "three")]);
    return { r, s };
input: null
signals:
  - { name: go, at: 1h }
agents:
  thinker:
    sequence: [ { returns: first }, { returns: second }, { returns: third } ]
`)
	res := r.workflowWith(sc, childDefs())
	if res.Status != scenario.StatusCompleted || string(res.Output) != `{"r":["first","second"],"s":["third"]}` {
		t.Fatalf("status %s failure %q output %s unused %v gaps %+v", res.Status, res.Failure, res.Output, res.Unused, res.Gaps)
	}
	if len(res.Unused) != 0 || len(res.Gaps) != 0 {
		t.Errorf("unused %v gaps %+v", res.Unused, res.Gaps)
	}
}

// A child cancelled by a failing all() did start in production, so it holds
// its place in spawn order.
func TestSimulateAgents_CancelledChildKeepsItsPlaceInTheSequence(t *testing.T) {
	r := newSimRig(t)
	sc := seqScenario(t, `
name: cancel
definition:
  id: cancelwf
  kind: workflow
  agents: [thinker]
  code: |
    try { all([() => agent("thinker", "a"), () => agent("thinker", JSON.parse("{").x)]); } catch (e) {}
    return agent("thinker", "b");
input: null
agents:
  thinker:
    sequence: [ { returns: A }, { returns: B } ]
`)
	res := r.workflowWith(sc, childDefs())
	if res.Status != scenario.StatusCompleted || string(res.Output) != `"B"` || len(res.Unused) != 0 {
		t.Fatalf("status %s failure %q output %s unused %v", res.Status, res.Failure, res.Output, res.Unused)
	}
}
