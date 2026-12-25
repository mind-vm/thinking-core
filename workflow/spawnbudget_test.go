package workflow

import (
	"context"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// A whole number arrives from goja as an int64, a fraction as a float64.
func TestSpawnBudget(t *testing.T) {
	sc, err := scenario.Parse([]byte("name: x\nworkflow: w\ninput: null\nagents: { a: { returns: one } }"))
	if err != nil {
		t.Fatal(err)
	}
	for budget, ok := range map[string]bool{"5000": true, "0": true, "1e6": true, "-1": false, "1.5": false, `"5000"`: false, "NaN": false} {
		rep, err := Simulate(context.Background(), Options{}, SimulationInput{Scenario: sc, Definition: Definition{ID: "w", Kind: KindWorkflow,
			Agents: map[string]int{"a": 1}, Code: `return agent("a", 1, { budgetMicros: ` + budget + ` });`}})
		if err != nil {
			t.Fatal(err)
		}
		r := rep.Runs[0]
		if got := r.Status == scenario.StatusCompleted; got != ok || !ok && !strings.Contains(r.Failure, "budgetMicros must be a whole number") {
			t.Errorf("budgetMicros: %s: %s %q", budget, r.Status, r.Failure)
		}
	}
}
