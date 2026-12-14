package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

func TestShadowRunLinesPrintTheDiff(t *testing.T) {
	yes := true
	r := scenario.Result{Run: 1, Status: "completed", Source: &scenario.SourceRef{InstanceID: "i-1", Version: 2},
		Diff: &scenario.ShadowDiff{
			Status:              scenario.StatusDiff{Real: "failed", Shadow: "completed"},
			Incomplete:          true,
			Limited:             []string{"effects", "later_turns"},
			OutputSame:          &yes,
			FirstCallDifference: &scenario.CallDifference{Index: 2, Real: "sendEmail", Shadow: "draftEmail"},
			Effects: scenario.EffectDiff{
				OnlyReal:   []scenario.RealEffect{{Name: "mail", Args: json.RawMessage(`["a"]`)}},
				OnlyShadow: []scenario.RealEffect{{Name: "mail", Args: json.RawMessage(`["b"]`)}, {Name: "notify"}},
			},
		}}
	got := strings.Join(shadowRunLines("s", r), "\n")
	for _, want := range []string{
		"diff: status failed -> completed;",
		"calls differ at 2 (real sendEmail, shadow draftEmail);",
		"effects only_real 1 (mail), only_shadow 2 (mail, notify)",
		"incomplete",
		"compared only in part: effects, later_turns",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	same := scenario.Result{Status: "completed", Diff: &scenario.ShadowDiff{
		Status: scenario.StatusDiff{Real: "completed", Shadow: "completed"}, CallsSame: true}}
	if g := strings.Join(shadowRunLines("s", same), "\n"); !strings.Contains(g, "diff: status completed (same); calls same; effects same") {
		t.Errorf("identical diff = %q", g)
	}
	if g := shadowRunLines("s", scenario.Result{Status: "completed"}); len(g) != 1 {
		t.Errorf("no diff, no line: %v", g)
	}
}
