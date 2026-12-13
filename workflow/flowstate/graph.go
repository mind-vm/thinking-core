package flowstate

import "github.com/mind-vm/thinking-core/workflow/diagram"

// index is the graph in the shape a path search wants.
type index struct {
	g     *diagram.Graph
	node  map[string]*diagram.Node
	out   map[string][]*diagram.Edge
	order []string
	// entries have no forward edge into them: where a run starts.
	entries []string
	// arms are the ways out of a branch node a run was seen to take (by node,
	// then handle), from its branch events; nil when the feed has none.
	arms map[string]map[string]bool
}

func newIndex(g *diagram.Graph) *index {
	ix := &index{g: g, node: map[string]*diagram.Node{}, out: map[string][]*diagram.Edge{}}
	hasIn := map[string]bool{}
	for _, n := range g.Nodes {
		ix.node[n.ID] = n
		ix.order = append(ix.order, n.ID)
	}
	for _, e := range g.Edges {
		ix.out[e.Source] = append(ix.out[e.Source], e)
		if !e.Back() {
			hasIn[e.Target] = true
		}
	}
	for _, id := range ix.order {
		if !hasIn[id] {
			ix.entries = append(ix.entries, id)
		}
	}
	return ix
}

// observable reports whether the node makes a gated call, so a run that went
// through it left a trace. A path between two traces may cross only nodes that
// leave none: a branch, a fork or join, the end, and code that calls no pack
// function. Crossing an observable node that was never visited would invent a
// step.
func (ix *index) observable(id string) bool {
	n := ix.node[id]
	switch n.Type {
	case diagram.KindAgent, diagram.KindApproval, diagram.KindEffect, diagram.KindWait, diagram.KindStage:
		return true
	case diagram.KindCode:
		// A "Verarbeitung" box has no function; a pack call has one.
		return n.Data["function"] != nil
	}
	return false
}

func (ix *index) isLoop(id string) bool {
	k, _ := ix.node[id].Data["kind"].(string)
	return k == "loop"
}

// guarded are the branches whose untaken arm says nothing until the run is
// over: a loop's exit is untaken while it iterates, and a try's catch is
// untaken until the body fails.
func (ix *index) guarded(id string) bool {
	k, _ := ix.node[id].Data["kind"].(string)
	return k == "loop" || k == "try"
}

type opts struct {
	err, back bool
	// errFirst demands that the path leaves the source over an error edge: a
	// failed call continues in the catch, not past it.
	errFirst bool
}

func isErrEdge(e *diagram.Edge) bool { return e.SourceHandle == "error" }

const maxPaths = 32

// path is a route through the graph: the nodes from the source to the target
// and the edges between them.
type path struct {
	nodes []string
	edges []*diagram.Edge
}

// shortest returns every shortest route from src to dst whose interior nodes
// are not observable. When src == dst it finds the shortest cycle, which is how
// a loop body of one node is entered again.
func (ix *index) shortest(src, dst string, o opts) []path {
	// What was seen decides before what is likely. A route that the observed
	// arms rule out is not a candidate, and when nothing is left the old
	// guess stands rather than no picture: an observation that contradicts
	// the diagram is no reason to show less than before.
	if len(ix.arms) > 0 {
		if ps := ix.search(src, dst, o, true); len(ps) > 0 {
			return ps
		}
	}
	return ix.search(src, dst, o, false)
}

// blocked reports whether the observed arms rule the edge out: it leaves a
// branch node over an arm no when() there was seen to take.
func (ix *index) blocked(e *diagram.Edge) bool {
	seen := ix.arms[e.Source]
	return seen != nil && armOf(ix.g.Branches[e.Source], e.SourceHandle) && !seen[e.SourceHandle]
}

func (ix *index) search(src, dst string, o opts, observed bool) []path {
	dist := map[string]int{src: 0}
	pred := map[string][]*diagram.Edge{}
	var goal []*diagram.Edge
	goalDist := -1
	queue := []string{src}
	for len(queue) > 0 {
		u := queue[0]
		queue = queue[1:]
		if goalDist >= 0 && dist[u]+1 > goalDist {
			break
		}
		// Only the source and non-observable nodes are walked through.
		if u != src && ix.observable(u) {
			continue
		}
		for _, e := range ix.out[u] {
			if e.Back() && !o.back || isErrEdge(e) && !o.err {
				continue
			}
			if o.errFirst && u == src && !isErrEdge(e) {
				continue
			}
			if observed && ix.blocked(e) {
				continue
			}
			v := e.Target
			if v == dst {
				d := dist[u] + 1
				if goalDist < 0 || d == goalDist {
					goalDist = d
					goal = append(goal, e)
				}
				if v != src {
					continue
				}
			}
			if d, seen := dist[v]; !seen {
				dist[v] = dist[u] + 1
				pred[v] = append(pred[v], e)
				queue = append(queue, v)
			} else if d == dist[u]+1 {
				pred[v] = append(pred[v], e)
			}
		}
	}
	if goalDist < 0 {
		return nil
	}
	var out []path
	var walk func(v string, d int, edges []*diagram.Edge)
	walk = func(v string, d int, edges []*diagram.Edge) {
		if len(out) >= maxPaths {
			return
		}
		if d == 0 {
			p := path{nodes: []string{src}}
			for i := len(edges) - 1; i >= 0; i-- {
				p.edges = append(p.edges, edges[i])
				p.nodes = append(p.nodes, edges[i].Target)
			}
			out = append(out, p)
			return
		}
		for _, e := range pred[v] {
			walk(e.Source, d-1, append(edges[:len(edges):len(edges)], e))
		}
	}
	for _, e := range goal {
		walk(e.Source, goalDist-1, []*diagram.Edge{e})
	}
	return out
}

// reachable lists the nodes a run can get to from id without making another
// observable call, forward edges only (back edges when back is set).
func (ix *index) reachable(id string, back bool) map[string]bool {
	seen := map[string]bool{}
	var walk func(u string)
	walk = func(u string) {
		for _, e := range ix.out[u] {
			// An error edge is the way out of a failure, not of the arm: a
			// catch is no more reachable for the try body's success.
			if e.Back() && !back || isErrEdge(e) {
				continue
			}
			if seen[e.Target] {
				continue
			}
			seen[e.Target] = true
			walk(e.Target)
		}
	}
	walk(id)
	return seen
}
