package flowstate

import (
	"fmt"

	"github.com/mind-vm/thinking-core/workflow/diagram"
)

// Obligation is something a set of scenarios owes a workflow: a stage no run
// reached, or a way out of a branch no run took.
type Obligation struct {
	Kind  string `json:"kind"` // "stage" or "arm"
	Node  string `json:"node"`
	Label string `json:"label"`
	Way   string `json:"way,omitempty"` // the arm's handle; empty for a stage
}

// Obligations lists what the state leaves uncovered: every stage node that is
// not done, and every way out of every branch or approval node that has no
// done edge. It is stricter than "no node is skipped" on purpose: idle means
// the runs do not say, and unknown is not proven, so only done is covered. A
// check that took idle for covered would let a branch nobody observed pass as
// tested. Back edges count like any other; a loop's way back is a way.
func Obligations(g *diagram.Graph, st State) []Obligation {
	out := []Obligation{}
	for _, n := range g.Nodes {
		if n.Type == diagram.KindStage && st.Nodes[n.ID].Status != StatusDone {
			out = append(out, Obligation{Kind: "stage", Node: n.ID, Label: label(n)})
		}
	}
	for _, n := range g.Nodes {
		arms, ok := g.Branches[n.ID]
		if !ok {
			continue
		}
		for _, arm := range arms {
			covered := false
			for _, e := range g.Edges {
				if e.Source != n.ID || e.SourceHandle != arm.Handle {
					continue
				}
				if st.Edges[e.ID] == EdgeDone || n.Data["kind"] == "try" && raisedTo(g, st, e) {
					covered = true
					break
				}
			}
			if !covered {
				out = append(out, Obligation{
					Kind: "arm", Node: n.ID, Way: arm.Handle,
					Label: fmt.Sprintf("%s: %s", label(n), armLabel(arm)),
				})
			}
		}
	}
	return out
}

// raisedTo reports whether a run came to the handler arm leads to. The way from
// the try itself stands for any error in it; a run takes the one from the step
// that failed.
func raisedTo(g *diagram.Graph, st State, arm *diagram.Edge) bool {
	for _, e := range g.Edges {
		if isErrEdge(e) && e.Target == arm.Target && e.Label == arm.Label && st.Edges[e.ID] == EdgeDone {
			return true
		}
	}
	return false
}

func label(n *diagram.Node) string {
	if s, _ := n.Data["label"].(string); s != "" {
		return s
	}
	return n.ID
}

func armLabel(a diagram.Arm) string {
	if a.Label != "" {
		return a.Label
	}
	return a.Handle
}
