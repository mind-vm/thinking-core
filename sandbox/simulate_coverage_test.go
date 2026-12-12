package sandbox

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mind-vm/thinking-core/llm"
)

// corePacks is every pack this package ships, built with fakes. A pack added
// here without a stance fails the test below, which is the point: a function
// with no stated simulation would be a silent gap in every host's tests.
func corePacks(client llm.Client) []Pack {
	return []Pack{
		RequirePack(),
		FetchPack(context.Background()),
		HttpModulePack(),
		MarkdownModulePack(),
		InputPack(nil),
		SleepPack(),
		AIPack(context.Background(), client, ""),
		SkillPack("custom", "return 1", "a skill"),
		SkillDiscoveryPack(nil),
		HelpPack(),
	}
}

func TestEverySandboxPackFunctionStatesItsSimulation(t *testing.T) {
	s := New(corePacks(nil)...)
	specs := s.Specs()
	if len(specs) == 0 {
		t.Fatal("no specs: the test would pass vacuously")
	}
	if gaps := SimulationGaps(specs); gaps != nil {
		t.Fatalf("functions with no simulation stance: %v", gaps)
	}
}

// A Compute function that leaves the sandbox must say so, because Compute runs
// real in a simulation by default; the declaration is what takes it off that
// default.
func TestComputeFunctionsThatReachOutsideDeclareNoSimulation(t *testing.T) {
	s := New(corePacks(nil)...)
	byName := map[string]FuncSpec{}
	for _, sp := range s.Specs() {
		byName[sp.Name] = sp
	}
	for _, name := range []string{"ai", "aiJSON"} {
		sp, ok := byName[name]
		if !ok {
			t.Fatalf("%s is not bound", name)
		}
		if sp.Class != Compute || sp.NoSimulation == "" || sp.Simulate != nil {
			t.Errorf("%s: class %v, NoSimulation %q, Simulate set %v; want Compute with a reason", name, sp.Class, sp.NoSimulation, sp.Simulate != nil)
		}
	}
	for _, name := range []string{"help", "skillList", "skillGet"} {
		if byName[name].Simulate == nil {
			t.Errorf("%s: want a pure Simulate", name)
		}
	}
}

type countingClient struct{ n atomic.Int32 }

func (c *countingClient) Name() string { return "counting" }
func (c *countingClient) Complete(context.Context, llm.CompletionRequest) (llm.CompletionResponse, error) {
	c.n.Add(1)
	return llm.CompletionResponse{}, nil
}
func (c *countingClient) Stream(ctx context.Context, r llm.CompletionRequest, _ func(string)) (llm.CompletionResponse, error) {
	return c.Complete(ctx, r)
}

// The behaviour behind the declaration: a simulated run never spends a model
// call, and the script is told the function is unavailable.
func TestSimulatedAIIsAGapNotAModelCall(t *testing.T) {
	cl := &countingClient{}
	s := New(corePacks(cl)...)
	s.SetPolicy(AllowAll)
	st, _ := NewSimState(nil)
	s.SetGate(GateConfig{Simulation: &Simulation{State: st}})
	for _, js := range []string{`ai("hi")`, `aiJSON("hi", {type:"string"})`} {
		_, err := s.Execute(js)
		if err == nil || !strings.Contains(err.Error(), "is not available in this run") {
			t.Fatalf("%s: err = %v, want the gap message", js, err)
		}
	}
	if n := cl.n.Load(); n != 0 {
		t.Fatalf("model calls = %d, want 0", n)
	}
}

// help, skillList and skillGet answer in a simulation exactly as they do for
// real, with nothing from the scenario.
func TestPureDiscoveryFunctionsAnswerInASimulation(t *testing.T) {
	s := New(corePacks(nil)...)
	s.SetPolicy(AllowAll)
	st, _ := NewSimState(nil)
	s.SetGate(GateConfig{Simulation: &Simulation{State: st}})
	out, err := s.Execute(`typeof help() + "," + Array.isArray(skillList()) + "," + typeof skillGet("help")`)
	if err != nil {
		t.Fatal(err)
	}
	if out != "string,true,string" {
		t.Fatalf("got %q", out)
	}
}
