package flowstate

import (
	"fmt"
	"sort"
	"strings"

	"github.com/mind-vm/thinking-core/workflow/diagram"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// maxCoverageNames is how many scenario names a node's message lists before
// it says there are more; a tooltip is not a table.
const maxCoverageNames = 3

// Coverage is what a set of simulated runs covered of a diagram: a node some
// run reached is done, with the number of runs that reached it as its badge
// and their scenarios as its message; a node no run reached is skipped, and
// not idle, because idle tells Flowit to clear a status and the point here is
// to show the gap. An edge any run went over is done.
//
// names[i] is the scenario of runs[i]; a run without a name is called by its
// position. Each run is read as Replay reads one, so a branch's untaken arm
// and the nodes between two calls come out as they do for an instance. Only
// the workflow's own calls count: a child agent's calls name no node of this
// diagram, and the child is shown by the workflow's spawn and wait.
//
// The badge counts runs, not calls: a node a loop passes three times in one
// run was still reached by one run, and that is what a reader asks of a
// scenario set ("did anything cover this?").
func Coverage(g *diagram.Graph, runs []scenario.Result, names []string) State {
	ix := newIndex(g)
	reached := map[string]int{}
	by := map[string][]string{}
	edges := map[string]bool{}
	for i, r := range runs {
		name := fmt.Sprintf("lauf %d", i+1)
		if i < len(names) && names[i] != "" {
			name = names[i]
		}
		st := Replay(g, visitsOf(g, ix, r.Calls))
		for id, ns := range st.Nodes {
			if ns.Status == StatusIdle || ns.Status == StatusSkipped {
				continue
			}
			reached[id]++
			if !contains(by[id], name) {
				by[id] = append(by[id], name)
			}
		}
		for id := range st.Edges {
			edges[id] = true
		}
	}
	out := State{Nodes: make(map[string]NodeStatus, len(ix.order)), Edges: map[string]string{}}
	for _, id := range ix.order {
		k := reached[id]
		if k == 0 {
			out.Nodes[id] = NodeStatus{Status: StatusSkipped}
			continue
		}
		out.Nodes[id] = NodeStatus{Status: StatusDone, Badge: fmt.Sprintf("%d×", k), Message: clipNames(by[id])}
	}
	for id := range edges {
		out.Edges[id] = EdgeDone
	}
	return out
}

// visitsOf is the visits a simulated run made, from the calls of its report.
// A call the diagram cannot place (no position, or a position in no node) is
// left out, as the fold leaves it out.
func visitsOf(g *diagram.Graph, ix *index, calls []scenario.CallEntry) []Visit {
	// The report may list a call more than once (a script that was run again
	// after a wait); one account per (Seq, Index) is what happened.
	last := map[key]scenario.CallEntry{}
	for _, c := range calls {
		if c.Agent != "" {
			continue
		}
		last[key{int64(c.Seq), c.Index}] = c
	}
	keys := make([]key, 0, len(last))
	for k := range last {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].seq != keys[j].seq {
			return keys[i].seq < keys[j].seq
		}
		return keys[i].index < keys[j].index
	})
	var seq []call
	for _, k := range keys {
		c := last[k]
		sites := make([]diagram.Pos, 0, len(c.Sites))
		for _, s := range c.Sites {
			sites = append(sites, diagram.Pos{Line: s[0], Col: s[1]})
		}
		id, ok := g.Locate(sites)
		if !ok {
			continue
		}
		if ix.node[id].Type == diagram.KindFork {
			if j, ok := g.JoinOf(id); ok {
				id = j
			}
		}
		status := StatusDone
		if failedVerdict(c.Verdict) || c.Error != "" {
			status = StatusError
		}
		seq = append(seq, call{key: k, node: id, name: c.Name, sites: fmt.Sprint(c.Sites), status: status})
	}
	return entries(seq)
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func clipNames(names []string) string {
	if len(names) <= maxCoverageNames {
		return strings.Join(names, ", ")
	}
	return strings.Join(names[:maxCoverageNames], ", ") + ", …"
}
