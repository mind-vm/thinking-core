package workflow

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// An exported case holds recorded production answers, and a simulation report
// is what the simulator role reads. So the exported file says where it came
// from, and the engine's queued simulation refuses it for a caller who may not
// read production. It is an accident guard: the person who holds the file can
// delete the block, and `workflow simulate` on it stays theirs.
func TestReplayCase_ExportedCaseIsRefusedForASimulatorAndNotForAReplayer(t *testing.T) {
	a := newReplayAPI(t, fullReplies, nil)
	ag := a.finishedFull()
	file := a.exportCase(ag.ID)
	if !strings.Contains(file, "\ncase:\n  instance: "+ag.ID+"\n  replay: ") || !strings.Contains(file, "  exported_at: ") {
		t.Fatalf("the file has no case block:\n%s", file)
	}
	sc, err := scenario.Parse([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	if sc.Case == nil || sc.Case.Instance != ag.ID || sc.Case.Replay == "" || sc.Case.ExportedAt == "" {
		t.Fatalf("case = %+v", sc.Case)
	}
	ctx, tid := context.Background(), a.tenant.ID

	for name, actor := range map[string]Actor{
		"simulator":  {Name: "sim", Roles: []string{"simulator"}},
		"author":     {Name: "alice", Roles: []string{AuthorRole, "simulator"}},
		"no roles":   {Name: "nobody"},
		"publisher":  {Name: "pat", Roles: []string{PublisherRole, "simulator"}},
		"ops reader": {Name: "ops", Roles: []string{MCPContentsRole, "simulator"}},
	} {
		_, err := a.eng.StartSimulation(ctx, tid, actor, SimulationRequest{Scenario: sc})
		if !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), "exported from production") || !strings.Contains(err.Error(), "workflow simulate") {
			t.Errorf("%s: err = %v, want the refusal naming production and `workflow simulate`", name, err)
		}
	}
	for name, actor := range map[string]Actor{
		"replay": {Name: "ci", Roles: []string{ReplayRole}},
		"shadow": {Name: "sh", Roles: []string{ShadowRole}},
		"admin":  {Admin: true},
	} {
		if _, err := a.eng.StartSimulation(ctx, tid, actor, SimulationRequest{Scenario: sc}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	// In process, as `workflow simulate` does: the file is already the
	// operator's own, so nothing here asks who they are.
	def, err := a.eng.GetDefinition(ctx, tid, "wf", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Simulate(ctx, a.eng.opts, SimulationInput{Scenario: sc, Definition: def}); errors.Is(err, ErrForbidden) {
		t.Errorf("in-process Simulate refused a case: %v", err)
	}
}

// A scenario that is not a case is untouched by the guard.
func TestStartSimulation_AScenarioWithoutACaseBlockNeedsNoReplayRole(t *testing.T) {
	s := newSimAPI(t, nil)
	sc := okScenario("plain")
	sc.Workflow = "invoicing"
	if _, err := s.eng.StartSimulation(context.Background(), s.tenant.ID, Actor{Name: "sim", Roles: []string{"simulator"}}, SimulationRequest{Scenario: sc}); err != nil && errors.Is(err, ErrForbidden) {
		t.Errorf("a plain scenario was refused as a case: %v", err)
	}
}
