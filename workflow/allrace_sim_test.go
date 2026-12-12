package workflow

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

func fanDefs() map[string]Definition {
	d := childDefs()
	for _, n := range []string{"primary", "backup", "quick", "slow", "fast", "fast2", "scorer"} {
		d[n] = simDef(n)
	}
	return d
}

func simOK(t *testing.T, file string) scenario.Result {
	t.Helper()
	r := newSimRig(t)
	res := r.workflowWith(loadSim(t, file), fanDefs())
	if res.Status != scenario.StatusCompleted || res.Expect == nil || !res.Expect.Passed {
		t.Fatalf("%s: status %s failure %q checks %+v", file, res.Status, res.Failure, res.Expect)
	}
	return res
}

func TestSimulateAllRace_AllTwoAgents(t *testing.T) {
	res := simOK(t, "all_two_agents.yaml")
	if string(res.Output) != `{"scorer":"7 of 10","thinker":"three lines"}` && string(res.Output) != `{"thinker":"three lines","scorer":"7 of 10"}` {
		t.Errorf("output = %s", res.Output)
	}
	if len(res.Unused) != 0 {
		t.Errorf("unused = %v", res.Unused)
	}
}

func TestSimulateAllRace_RaceFirstListedWinsAndTheOtherIsKilled(t *testing.T) {
	res := simOK(t, "race_first_wins.yaml")
	if a := agentNamed(res, "backup"); a == nil || a.Status != scenario.StatusKilled {
		t.Errorf("backup = %+v", a)
	}
	// The listed order is only the tie-break: an agent that sleeps loses to
	// one that does not, wherever it is listed.
	sc := loadSim(t, "race_first_wins.yaml")
	sc.Agents["primary"] = scenario.AgentAnswer{LLM: []scenario.LLMReply{{Script: "sleep(60000);\nanswer(\"slow primary\")"}}}
	r := newSimRig(t)
	got := r.workflowWith(sc, fanDefs())
	if got.Status != scenario.StatusCompleted || string(got.Output) != `{"index":1,"value":"from the backup"}` {
		t.Fatalf("slow primary: %s %q output %s", got.Status, got.Failure, got.Output)
	}
}

func TestSimulateAllRace_TimeoutRunsOnTheVirtualClock(t *testing.T) {
	begin := time.Now()
	res := simOK(t, "all_timeout.yaml")
	if time.Since(begin) > 20*time.Second {
		t.Errorf("the simulation took %v of real time for a two hour sleep", time.Since(begin))
	}
	if a := agentNamed(res, "slow"); a == nil || a.Status != scenario.StatusKilled {
		t.Errorf("slow = %+v", a)
	}
	// Within the timeout the same workflow finishes.
	sc := loadSim(t, "all_timeout.yaml")
	sc.Agents["slow"] = scenario.AgentAnswer{Answer: scenario.Answer{Returns: json.RawMessage(`"in time"`)}}
	sc.Expect = nil
	r := newSimRig(t)
	got := r.workflowWith(sc, fanDefs())
	if got.Status != scenario.StatusCompleted || string(got.Output) != `"finished in time"` {
		t.Fatalf("fast slow: %s %q output %s", got.Status, got.Failure, got.Output)
	}
}

// The failure of one branch throws in a simulation as it does in the engine,
// and a script that catches it goes on.
func TestSimulateAllRace_FailureThrowsAndIsCaught(t *testing.T) {
	sc2 := loadSim(t, "all_two_agents.yaml")
	d := draftOf(t, sc2)
	d.Code = `
try { all([() => agent("thinker", "a"), () => agent("scorer", "b")]); return "no error"; }
catch (e) { return e.message; }`
	sc2.Agents["scorer"] = scenario.AgentAnswer{Answer: scenario.Answer{Error: ptr("the model is down")}}
	sc2.Expect = nil
	res, err := Simulate(context.Background(), newSimRig(t).opts, SimulationInput{Scenario: sc2, Definition: d, Agents: fanDefs()})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(res.Runs[0].Output), `agent(\"scorer\") failed: the model is down`) {
		t.Fatalf("output = %s", res.Runs[0].Output)
	}
}

func ptr(s string) *string { return &s }

// One workflow, once in the engine and once in the simulator, must end the
// same way: a simulation that passes where production breaks is worse than
// none. The children are the same agents: fast ones answer at once, the slow
// one never does in the engine (its model hangs) and sleeps past every
// timeout in the simulator.
func TestAllRace_SimulatorAndEngineAgree(t *testing.T) {
	const code = `
const a = all([() => agent("fast", "1"), () => agent("fast2", "2")]);
const w = race([() => agent("slow", "3"), () => agent("fast", "4")]);
let t = "none";
try { all([() => agent("slow", "5")], { timeout: input.timeout }); } catch (e) { t = e.name; }
return { a, w, t };`
	const input = `{"timeout":400}`

	// The engine.
	r := newChildRig(t, map[string][]string{
		"fast-m":  {fakellm.Script(`answer("quick")`), fakellm.Script(`answer("quick")`), fakellm.Script(`answer("quick")`)},
		"fast2-m": {fakellm.Script(`answer("quick2")`)},
		"slow-m":  {fakellm.Hang, fakellm.Hang},
	}, nil)
	for _, n := range []string{"fast", "fast2", "slow"} {
		r.defineAgent(n, n+"-m")
	}
	r.defineParent("wf", code, []string{"fast", "fast2", "slow"})
	r.run()
	ag := r.startInstance("wf", input)
	eng := r.waitStatus(ag.ID, StatusCompleted, 60*time.Second)

	// The simulator.
	sc, err := scenario.Parse([]byte(`
name: parity
definition: {id: wf, kind: workflow, agents: [fast, fast2, slow], code: "return 1;"}
input: {timeout: 400}
agents:
  fast: { returns: "quick" }
  fast2: { returns: "quick2" }
  slow:
    llm:
      - script: |
          sleep(7200000);
          answer("never in time")
      - script: |
          sleep(7200000);
          answer("never in time")
`))
	if err != nil {
		t.Fatal(err)
	}
	d := draftOf(t, sc)
	d.Code = code
	rep, err := Simulate(context.Background(), newSimRig(t).opts, SimulationInput{Scenario: sc, Definition: d, Agents: fanDefs()})
	if err != nil {
		t.Fatal(err)
	}
	sim := rep.Runs[0]
	if sim.Status != scenario.StatusCompleted {
		t.Fatalf("simulator: %s %q", sim.Status, sim.Failure)
	}
	norm := func(raw string) string {
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(m)
		return string(b)
	}
	if eng.Output == nil {
		t.Fatal("engine: no output")
	}
	if got, want := norm(string(sim.Output)), norm(*eng.Output); got != want {
		t.Fatalf("simulator output %s\nengine output    %s", got, want)
	}
	t.Logf("both: %s", norm(*eng.Output))
}

// A fan-out that throws after starting an agent cancels it in a simulation
// too, and the script's catch runs: nothing hangs on a child nobody waits for.
func TestSimulateAllRace_ThrowAfterSpawnCancelsTheChild(t *testing.T) {
	sc := loadSim(t, "all_two_agents.yaml")
	d := draftOf(t, sc)
	d.Code = `
try { all([() => agent("thinker", "a"), () => agent("scorer", "")]); return "no error"; }
catch (e) { return e.message; }`
	sc.Expect = nil
	rep, err := Simulate(context.Background(), newSimRig(t).opts, SimulationInput{Scenario: sc, Definition: d, Agents: fanDefs()})
	if err != nil {
		t.Fatal(err)
	}
	res := rep.Runs[0]
	if res.Status != scenario.StatusCompleted || !strings.Contains(string(res.Output), "first message") {
		t.Fatalf("status %s %q output %s", res.Status, res.Failure, res.Output)
	}
	if a := agentNamed(res, "thinker"); a == nil || a.Status != scenario.StatusKilled {
		t.Errorf("thinker = %+v, want killed", a)
	}
}
