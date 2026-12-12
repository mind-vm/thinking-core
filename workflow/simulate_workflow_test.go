package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// draftOf is the workflow a scenario carries inline, as the driver gets it.
func draftOf(t *testing.T, sc *scenario.Scenario) Definition {
	t.Helper()
	d, err := ParseDraft(sc.Definition)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func wfRun(t *testing.T, r *simRig, file string) scenario.Result {
	t.Helper()
	sc := loadSim(t, file)
	return r.one(sc, draftOf(t, sc), "")
}

func TestSimulateWorkflow_StagesReadEffectOutput(t *testing.T) {
	r := newSimRig(t)
	res := wfRun(t, r, "workflow_stages.yaml")
	if res.Status != scenario.StatusCompleted || res.Expect == nil || !res.Expect.Passed {
		t.Fatalf("status %s failure %q checks %+v", res.Status, res.Failure, res.Expect)
	}
	if !reflect.DeepEqual(res.Stages, []string{"lookup", "notify"}) {
		t.Errorf("stages = %v", res.Stages)
	}
	if string(res.Output) != `{"customer":"K-7","receipt":"queued"}` {
		t.Errorf("output = %s", res.Output)
	}
	if c := callNamed(res, "crm.lookup"); c == nil || c.Source != "scenario" {
		t.Errorf("crm.lookup = %+v", c)
	}
	// wf.stage is bookkeeping, not an effect that would leave the system.
	for _, e := range res.Effects {
		if strings.HasPrefix(e.Name, "wf.") {
			t.Errorf("effect %s listed", e.Name)
		}
	}
	if res.Model.Calls != 0 {
		t.Errorf("a workflow asked the model %d times", res.Model.Calls)
	}
	if n := r.caps.reals(); n != 0 || r.deliver.Load() != 0 {
		t.Errorf("real handlers %d, deliveries %d", n, r.deliver.Load())
	}
}

// Regel 2 holds in a simulation because the simulation builds the loop with
// the workflow policy, not a copy of it.
func TestSimulateWorkflow_DirectExternalIsDenied(t *testing.T) {
	r := newSimRig(t)
	res := wfRun(t, r, "workflow_refused_external.yaml")
	if res.Status != scenario.StatusFailed || !res.Expect.Passed {
		t.Fatalf("status %s failure %q checks %+v", res.Status, res.Failure, res.Expect)
	}
	if !strings.Contains(res.Failure, "reaches the world directly") {
		t.Errorf("failure = %q, want the Regel 2 denial", res.Failure)
	}
	if c := callNamed(res, "sendMail"); c == nil || c.Verdict != "deny" {
		t.Errorf("sendMail = %+v, want deny", c)
	}
}

func TestSimulateWorkflow_ContinueAsNew(t *testing.T) {
	r := newSimRig(t)
	res := wfRun(t, r, "workflow_continue.yaml")
	if res.Status != scenario.StatusCompleted || !res.Expect.Passed {
		t.Fatalf("status %s failure %q checks %+v", res.Status, res.Failure, res.Expect)
	}
}

func TestSimulateWorkflow_UnansweredReadIsAGap(t *testing.T) {
	r := newSimRig(t)
	res := wfRun(t, r, "workflow_gap.yaml")
	if len(res.Gaps) != 1 || res.Gaps[0].Name != "crm.lookup" {
		t.Fatalf("gaps = %+v", res.Gaps)
	}
	if res.Status != scenario.StatusFailed || !res.Expect.Passed {
		t.Fatalf("status %s failure %q checks %+v", res.Status, res.Failure, res.Expect)
	}
	if !reflect.DeepEqual(res.Stages, []string{"lookup"}) {
		t.Errorf("stages = %v: the stage after the gap must not be reached", res.Stages)
	}
	// Without allow_gaps the same run fails its automatic check.
	sc := loadSim(t, "workflow_gap.yaml")
	sc.Expect.AllowGaps = false
	if res := r.one(sc, draftOf(t, sc), ""); res.Expect.Passed {
		t.Error("a gap passed without allow_gaps")
	}
}

func TestSimulateWorkflow_StagesAreExactAndOrdered(t *testing.T) {
	r := newSimRig(t)
	for name, stages := range map[string][]string{
		"reordered": {"notify", "lookup"},
		"partial":   {"lookup"},
		"extra":     {"lookup", "notify", "done"},
	} {
		sc := loadSim(t, "workflow_stages.yaml")
		sc.Expect.Stages = stages
		res := r.one(sc, draftOf(t, sc), "")
		var stageCheck *scenario.Check
		for _, c := range res.Expect.Checks {
			if c.Check == "stages" {
				stageCheck = &c
			}
		}
		if res.Expect.Passed || stageCheck == nil || stageCheck.Passed {
			t.Errorf("%s: stages %v passed: %+v", name, stages, res.Expect)
		}
	}
	sc := loadSim(t, "workflow_stages.yaml")
	sc.Expect.Output = json.RawMessage(`{"customer":"other"}`)
	if res := r.one(sc, draftOf(t, sc), ""); res.Expect.Passed {
		t.Error("a wrong output passed")
	}
}

func TestSimulateWorkflow_Refusals(t *testing.T) {
	r := newSimRig(t)
	sc := loadSim(t, "workflow_stages.yaml")
	good := draftOf(t, sc)

	// A scenario for a workflow run against an agent definition.
	if _, err := Simulate(context.Background(), r.opts, SimulationInput{Scenario: sc, Definition: simDef("a")}); !errors.Is(err, ErrInvalidDefinition) {
		t.Errorf("kind mismatch: %v", err)
	}
	// Code the publish check refuses is refused here.
	bad := good
	bad.Code = `if (input.a) { return 1; }`
	if _, err := Simulate(context.Background(), r.opts, SimulationInput{Scenario: sc, Definition: bad}); !errors.Is(err, ErrInvalidDefinition) {
		t.Errorf("bad code: %v", err)
	}
}
