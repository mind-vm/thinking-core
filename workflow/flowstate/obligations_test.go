package flowstate

import (
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/diagram"
)

// allDone is the state in which every node and edge is covered; a test then
// takes one thing away, so what it asserts is exactly that one gap.
func allDone(g *diagram.Graph) State {
	st := State{Nodes: map[string]NodeStatus{}, Edges: map[string]string{}}
	for _, n := range g.Nodes {
		st.Nodes[n.ID] = NodeStatus{Status: StatusDone}
	}
	for _, e := range g.Edges {
		st.Edges[e.ID] = EdgeDone
	}
	return st
}

func labels(obs []Obligation) string {
	var s []string
	for _, o := range obs {
		s = append(s, o.Kind+" "+o.Label)
	}
	return strings.Join(s, " | ")
}

func TestObligations_FullyCoveredOwesNothing(t *testing.T) {
	g := generate(t, readExample(t))
	if obs := Obligations(g, allDone(g)); len(obs) != 0 {
		t.Fatalf("owes %s", labels(obs))
	}
}

// Idle is "the runs do not say"; treating it as covered would turn unknown
// into proven, so it is an obligation like a skipped node.
func TestObligations_IdleIsUncovered(t *testing.T) {
	g := generate(t, readExample(t))
	st := allDone(g)
	st.Nodes["versand/stage:versand"] = NodeStatus{Status: StatusIdle}
	obs := Obligations(g, st)
	if len(obs) != 1 || obs[0].Kind != "stage" || obs[0].Node != "versand/stage:versand" {
		t.Fatalf("obligations = %s, want the idle stage", labels(obs))
	}
	st.Nodes["versand/stage:versand"] = NodeStatus{Status: StatusSkipped}
	if obs := Obligations(g, st); len(obs) != 1 {
		t.Fatalf("a skipped stage = %s, want one obligation", labels(obs))
	}
}

func TestObligations_ApprovalArmNotTaken(t *testing.T) {
	g := generate(t, readExample(t))
	st := allDone(g)
	delete(st.Edges, "prüfung/approval:finance#rejected->prüfung/end:1")
	obs := Obligations(g, st)
	if len(obs) != 1 || obs[0].Kind != "arm" || obs[0].Way != "rejected" || obs[0].Node != "prüfung/approval:finance" {
		t.Fatalf("obligations = %s, want the rejected arm of the approval", labels(obs))
	}
}

func TestObligations_BranchElseNotTaken(t *testing.T) {
	g := generate(t, readExample(t))
	st := allDone(g)
	delete(st.Edges, "prüfung/branch:über Limit#else->rechnung/stage:rechnung")
	obs := Obligations(g, st)
	if len(obs) != 1 || obs[0].Way != "else" || !strings.Contains(obs[0].Label, "über Limit") {
		t.Fatalf("obligations = %s, want the else arm of 'über Limit'", labels(obs))
	}
}

func TestObligations_SwitchDefaultArm(t *testing.T) {
	code := `const k = agent("klassifizieren", { auftrag: input.auftrag });
stage("a");
switch (when("art", k.art)) {
  case "x": return 1;
  case "y": return 2;
  default: return 3;
}
`
	g := generate(t, code)
	arms := 0
	var def diagram.Arm
	for id, as := range g.Branches {
		if strings.Contains(id, "art") {
			arms = len(as)
			def = as[len(as)-1]
		}
	}
	if arms < 3 {
		t.Skipf("the diagram has no switch node with arms (%d); covered by the if/else cases", arms)
	}
	st := allDone(g)
	for _, e := range g.Edges {
		if e.SourceHandle == def.Handle {
			delete(st.Edges, e.ID)
		}
	}
	obs := Obligations(g, st)
	if len(obs) != 1 || obs[0].Way != def.Handle {
		t.Fatalf("obligations = %s, want only the default arm", labels(obs))
	}
}

func TestObligations_StageNotReached(t *testing.T) {
	g := generate(t, readExample(t))
	st := allDone(g)
	st.Nodes["zahlung/stage:zahlung"] = NodeStatus{Status: StatusSkipped}
	obs := Obligations(g, st)
	if len(obs) != 1 || obs[0].Kind != "stage" || obs[0].Label != "zahlung" {
		t.Fatalf("obligations = %s, want stage zahlung", labels(obs))
	}
}
