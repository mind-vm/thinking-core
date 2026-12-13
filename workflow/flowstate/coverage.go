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

// Coverage is what a set of simulated runs covered of a diagram, in three
// states a reader can trust:
//
//   - done: some run provably went through the node. The badge is how many
//     runs did, the message names their scenarios (first three, then "…").
//     Edges a run provably went over are done.
//   - skipped: no run can have gone through it. Every run either was shown not
//     to reach it, or ended before it.
//   - idle: the runs do not say. A branch that was not observed (a test
//     without when(), an old report) leaves both of its ways open, and what
//     only they lead to stays unknown. Idle is the honest answer; skipped
//     would claim the gap and done would claim the node.
//
// names[i] is the scenario of runs[i]; a run without a name is called by its
// position. Only the workflow's own calls count: a child agent's calls name
// no node of this diagram, and the child is shown by the workflow's spawn and
// wait. The badge counts runs, not calls ("did anything cover this?"). A call
// that still waits when its run ends counts as reached: the run is at it.
//
// Unlike an instance's state this does not guess a route between two calls
// from the shortest path: a guess credits an edge nobody took, and a coverage
// number is read as proof. What a run did is what it observed, see analyse.
func Coverage(g *diagram.Graph, runs []scenario.Result, names []string) State {
	ix := newIndex(g)
	reached := map[string]int{}
	by := map[string][]string{}
	possible := map[string]bool{}
	edges := map[string]bool{}
	for i, r := range runs {
		name := fmt.Sprintf("lauf %d", i+1)
		if i < len(names) && names[i] != "" {
			name = names[i]
		}
		a := analyse(g, ix, r)
		for id := range a.possible {
			possible[id] = true
		}
		for id := range a.definite {
			reached[id]++
			if !contains(by[id], name) {
				by[id] = append(by[id], name)
			}
		}
		for id := range a.edges {
			edges[id] = true
		}
	}
	out := State{Nodes: make(map[string]NodeStatus, len(ix.order)), Edges: map[string]string{}}
	for _, id := range ix.order {
		switch k := reached[id]; {
		case k > 0:
			out.Nodes[id] = NodeStatus{Status: StatusDone, Badge: fmt.Sprintf("%d×", k), Message: clipNames(by[id])}
		case possible[id]:
			out.Nodes[id] = NodeStatus{Status: StatusIdle}
		default:
			out.Nodes[id] = NodeStatus{Status: StatusSkipped}
		}
	}
	for id := range edges {
		out.Edges[id] = EdgeDone
	}
	return out
}

// runView is what one run observed of the diagram.
type runView struct {
	visited map[string]bool // nodes with a gated call, by the call's place
	errored map[string]bool // those whose call failed
	last    string          // the node of the run's last call
	// placed is false when a call of the run could not be put on the diagram
	// (a report without positions): then nothing can be said about what lies
	// between the calls.
	placed bool
	// arms are the ways out of a branch a when() was seen to take, by node.
	// A node with an entry was reached; a nil set says the arm is not known
	// (a switch's value is no verdict).
	arms map[string]map[string]bool
}

// analysis is what one run proves (definite, edges) and allows (possible).
type analysis struct {
	definite map[string]bool
	possible map[string]bool
	edges    map[string]bool
}

// analyse floods the diagram from where the run started along only the ways it
// can have gone (the possible nodes and edges): a branch takes the arms its
// when() was seen to take, a call that did not happen blocks the way to it,
// and a run that did not complete goes no further than its last call. What
// every way from the start to where the run ended passes is definite. That is
// the whole difference from a route guess: a diamond whose arms merge again
// proves the merge, and says nothing of either arm.
func analyse(g *diagram.Graph, ix *index, r scenario.Result) analysis {
	v := viewOf(g, ix, r)
	all := func() analysis {
		a := analysis{definite: map[string]bool{}, possible: map[string]bool{}, edges: map[string]bool{}}
		for _, id := range ix.order {
			a.possible[id] = true
		}
		for id := range v.visited {
			a.definite[id] = true
		}
		for id := range v.arms {
			a.definite[id] = true
		}
		return a
	}
	completed := r.Status == scenario.StatusCompleted
	if !v.placed || (!completed && v.last == "") {
		return all()
	}

	// The flood.
	pn := map[string]bool{}
	pe := map[string]*diagram.Edge{}
	var queue []string
	add := func(id string) {
		if !pn[id] {
			pn[id] = true
			queue = append(queue, id)
		}
	}
	for _, id := range ix.entries {
		add(id)
	}
	for id := range v.visited {
		add(id)
	}
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		if !completed && u == v.last {
			continue
		}
		arms, observed := v.arms[u]
		var outs []*diagram.Edge
		hasErr := false
		for _, e := range ix.out[u] {
			if isErrEdge(e) {
				hasErr = true
			}
		}
		for _, e := range ix.out[u] {
			switch {
			case isErrEdge(e):
				if !v.errored[u] {
					continue
				}
			case v.errored[u] && hasErr:
				continue
			}
			if observed && arms != nil && !arms[e.SourceHandle] {
				continue
			}
			t := e.Target
			if ix.observable(t) && !v.visited[t] {
				continue
			}
			outs = append(outs, e)
		}
		for _, e := range outs {
			pe[e.ID] = e
			add(e.Target)
		}
	}

	a := analysis{definite: map[string]bool{}, possible: pn, edges: map[string]bool{}}
	// Where the run ended.
	var terminal []string
	if completed {
		for id := range pn {
			if ix.node[id].Type == diagram.KindEnd {
				terminal = append(terminal, id)
			}
		}
	} else {
		terminal = []string{v.last}
	}
	sort.Strings(terminal)
	for id := range v.visited {
		a.definite[id] = true
	}
	for id, arms := range v.arms {
		a.definite[id] = true
		for _, e := range ix.out[id] {
			if pe[e.ID] != nil && (arms == nil || arms[e.SourceHandle]) && len(arms) > 0 {
				a.edges[e.ID] = true
				a.definite[e.Target] = true
			}
		}
	}
	if len(terminal) == 0 {
		return a
	}
	// connected: can the end be reached from the start without the node or
	// edge that is left out?
	connected := func(skipNode, skipEdge string) bool {
		seen := map[string]bool{}
		var stack []string
		for _, id := range ix.entries {
			if id != skipNode && pn[id] {
				seen[id] = true
				stack = append(stack, id)
			}
		}
		for len(stack) > 0 {
			u := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for _, e := range ix.out[u] {
				if pe[e.ID] == nil || e.ID == skipEdge || e.Target == skipNode || seen[e.Target] {
					continue
				}
				seen[e.Target] = true
				stack = append(stack, e.Target)
			}
		}
		for _, t := range terminal {
			if seen[t] {
				return true
			}
		}
		return false
	}
	if !connected("", "") {
		// The run went somewhere the flood cannot follow (a loop's way back
		// through a call this reading blocked): only what was seen is proven.
		return a
	}
	for id := range pn {
		if !a.definite[id] && !connected(id, "") {
			a.definite[id] = true
		}
	}
	for id := range pe {
		if !a.edges[id] && !connected("", id) {
			a.edges[id] = true
		}
	}
	return a
}

// viewOf reads a run's report: which nodes its calls were in and which ways
// its when() calls decided.
func viewOf(g *diagram.Graph, ix *index, r scenario.Result) runView {
	v := runView{visited: map[string]bool{}, errored: map[string]bool{}, arms: map[string]map[string]bool{}, placed: true}
	// The report may list a call more than once (a script that was run again
	// after a wait); one account per (Seq, Index) is what happened.
	last := map[key]scenario.CallEntry{}
	for _, c := range r.Calls {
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
	for _, k := range keys {
		c := last[k]
		if c.Name == "wf.correlate" {
			// Bookkeeping with no node on the diagram. Left to Locate it would
			// find no node, and a call that finds none marks the whole run as
			// not placeable and drops every edge of the coverage.
			continue
		}
		sites := make([]diagram.Pos, 0, len(c.Sites))
		for _, s := range c.Sites {
			sites = append(sites, diagram.Pos{Line: s[0], Col: s[1]})
		}
		id, ok := g.Locate(sites)
		if !ok {
			v.placed = false
			continue
		}
		if ix.node[id].Type == diagram.KindFork {
			// The wait at a fork is the join waiting.
			if j, ok := g.JoinOf(id); ok {
				id = j
			}
		}
		v.visited[id] = true
		v.last = id
		if failedVerdict(c.Verdict) || c.Error != "" {
			v.errored[id] = true
		}
	}
	for _, b := range r.Branches {
		w, ok := g.WhenAt(diagram.Pos{Line: b.Line, Col: b.Col})
		if !ok {
			continue
		}
		handle := w.False
		if b.Value {
			handle = w.True
		}
		if handle == "" {
			if _, seen := v.arms[w.Node]; !seen {
				v.arms[w.Node] = nil
			}
			continue
		}
		if v.arms[w.Node] == nil {
			v.arms[w.Node] = map[string]bool{}
		}
		v.arms[w.Node][handle] = true
	}
	return v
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
