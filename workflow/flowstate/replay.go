package flowstate

import (
	"fmt"
	"sort"

	"github.com/mind-vm/thinking-core/workflow/diagram"
)

// Visit is one entry of a run into a node that makes gated calls, in the
// order the run made them. The caller has already decided what the entry's
// status and message are; Replay decides what happened between the entries.
type Visit struct {
	Node    string
	Status  string
	Message string
}

// Replay is the state a run leaves on the diagram, read off the nodes it
// visited. It treats the run as ended (a simulated run is), so the end node
// the run came to is marked too; Fold uses replay directly because a live
// instance may still be going.
//
// Everything between two visits is inferred, never recorded, because `when()`
// is not a gated call: the nodes and edges on the shortest route from one
// visited node to the next are done, and the arms of a branch on that route
// that the run did not take are skipped. A route that is not unique marks
// only what all candidates share, and a visit no route leads to is marked
// alone: showing a guess would be worse than showing less.
func Replay(g *diagram.Graph, visits []Visit) State {
	return replay(g, visits, true, nil)
}

type runner struct {
	ix     *index
	node   map[string]NodeStatus
	edge   map[string]string
	count  map[string]int
	taken  map[string]int // edge ID -> times a route went over it
	routes []routeNote
	// entries are the visits that found a place in the graph, oldest first.
	entries []string
	in      map[int][]*diagram.Edge // entry index -> edges into it
}

// routeNote remembers a unique route for the skip pass, which needs to know
// every arm any traversal took before it may call one untaken.
type routeNote struct{ nodes []string }

func replay(g *diagram.Graph, visits []Visit, ended bool, arms map[string]map[string]bool) State {
	ix := newIndex(g)
	ix.arms = arms
	r := &runner{ix: ix, node: map[string]NodeStatus{}, edge: map[string]string{}, count: map[string]int{}, taken: map[string]int{}, in: map[int][]*diagram.Edge{}}

	for _, v := range visits {
		if ix.node[v.Node] == nil {
			continue
		}
		r.enter(v)
	}
	if ended && len(r.entries) > 0 {
		r.finish(visits)
	}
	r.observe()
	r.skip(ended)
	r.forkArms()
	for i, id := range r.entries {
		if r.node[id].Status == StatusRunning {
			for _, e := range r.in[i] {
				r.edge[e.ID] = EdgeActive
			}
		}
	}
	return r.state()
}

// enter records one visit and the route that led to it.
func (r *runner) enter(v Visit) {
	failed := false
	if len(r.entries) > 0 {
		failed = r.node[r.entries[len(r.entries)-1]].Status == StatusError
	}
	idx := len(r.entries)
	r.entries = append(r.entries, v.Node)

	var p *route
	if idx == 0 {
		p = r.fromStart(v.Node)
	} else {
		// The newest entry is the usual source; older ones only when it
		// leads nowhere, which is how parallel arms are told apart: the
		// second arm is reached from the fork, not from the first arm.
		for s := idx - 1; s >= 0 && p == nil; s-- {
			p = r.between(r.entries[s], v.Node, failed && s == idx-1)
		}
	}
	var in []*diagram.Edge
	if p != nil {
		in = r.apply(p)
	}
	// The wait at a fork is the join: every arm that came before has an edge
	// into it, and a route found from the newest arm covers only that one.
	if r.ix.node[v.Node].Type == diagram.KindJoin {
		for _, e := range r.ix.g.Edges {
			if e.Target == v.Node && !e.Back() && r.node[e.Source].Status != "" && r.node[e.Source].Status != StatusSkipped {
				if r.edge[e.ID] == "" {
					r.edge[e.ID] = EdgeDone
				}
				in = append(in, e)
			}
		}
	}
	r.in[idx] = in
	r.count[v.Node]++
	r.node[v.Node] = NodeStatus{Status: v.Status, Message: v.Message}
}

type route struct {
	path
	unique bool
	// from is the source node: already marked by its own visit, so not
	// marked again as interior. A route from the start of the diagram has none.
	virtual bool
}

func (r *runner) fromStart(dst string) *route {
	var best *route
	for _, s := range r.ix.entries {
		if s == dst {
			return &route{path: path{nodes: []string{dst}}, unique: true, virtual: true}
		}
		if r.ix.observable(s) {
			continue
		}
		for _, o := range []opts{{}, {back: true}, {err: true, back: true}} {
			ps := r.ix.shortest(s, dst, o)
			if len(ps) > 0 {
				if best == nil || len(ps[0].nodes) < len(best.nodes) {
					best = merge(ps)
					best.virtual = true
				}
				break
			}
		}
	}
	return best
}

// between finds how a run got from one visited node to the next.
func (r *runner) between(src, dst string, srcFailed bool) *route {
	var tries []opts
	if srcFailed {
		tries = []opts{{err: true, errFirst: true}, {}, {err: true}, {back: true}, {err: true, back: true}}
	} else {
		tries = []opts{{}, {back: true}, {err: true}, {err: true, back: true}}
	}
	for _, o := range tries {
		if ps := r.ix.shortest(src, dst, o); len(ps) > 0 {
			return merge(ps)
		}
	}
	return nil
}

// merge keeps what every candidate route shares.
func merge(ps []path) *route {
	if len(ps) == 1 {
		return &route{path: ps[0], unique: true}
	}
	nodes := map[string]int{}
	edges := map[string]int{}
	for _, p := range ps {
		seenN, seenE := map[string]bool{}, map[string]bool{}
		for _, n := range p.nodes {
			if !seenN[n] {
				seenN[n] = true
				nodes[n]++
			}
		}
		for _, e := range p.edges {
			if !seenE[e.ID] {
				seenE[e.ID] = true
				edges[e.ID]++
			}
		}
	}
	out := &route{}
	for _, n := range ps[0].nodes {
		if nodes[n] == len(ps) {
			out.nodes = append(out.nodes, n)
		}
	}
	for _, e := range ps[0].edges {
		if edges[e.ID] == len(ps) {
			out.edges = append(out.edges, e)
		}
	}
	return out
}

// apply marks a route and returns the edges into its last node.
func (r *runner) apply(p *route) []*diagram.Edge {
	first := 1
	if p.virtual {
		first = 0
	}
	last := len(p.nodes) - 1
	for i, n := range p.nodes {
		// The target is marked by its own visit (or, after the last visit,
		// by finish), and the source by the visit before it.
		if i < first || i == last {
			continue
		}
		if r.node[n].Status == "" || r.node[n].Status == StatusSkipped {
			r.node[n] = NodeStatus{Status: StatusDone}
		}
		r.count[n]++
	}
	var in []*diagram.Edge
	for _, e := range p.edges {
		st := EdgeDone
		if isErrEdge(e) {
			st = EdgeError
		}
		r.edge[e.ID] = st
		r.taken[e.ID]++
	}
	if p.unique {
		r.routes = append(r.routes, routeNote{nodes: p.nodes})
	}
	if len(p.edges) > 0 {
		in = append(in, p.edges[len(p.edges)-1])
	}
	return in
}

// finish marks the end the run came to: the one end node reachable from the
// last visit without another call. With two, the run's last act did not decide
// which, and the ends stay idle (ADR-0029).
func (r *runner) finish(visits []Visit) {
	last := r.entries[len(r.entries)-1]
	if r.node[last].Status == StatusRunning {
		return
	}
	// A run that ended after a failed call went on through a catch.
	failed := r.node[last].Status == StatusError
	// The ends reachable through nodes that make no call.
	// Only the ways the run was seen to take, when it was seen: this is where
	// two ends can be told apart that no call separates (a return in each arm).
	endsOf := func(observed bool) []string {
		var ends []string
		seen := map[string]bool{last: true}
		var walk func(u string)
		walk = func(u string) {
			for _, e := range r.ix.out[u] {
				v := e.Target
				if seen[v] || isErrEdge(e) && !failed || observed && r.ix.blocked(e) {
					continue
				}
				seen[v] = true
				if r.ix.node[v].Type == diagram.KindEnd {
					ends = append(ends, v)
					continue
				}
				if !r.ix.observable(v) {
					walk(v)
				}
			}
		}
		walk(last)
		return ends
	}
	ends := endsOf(len(r.ix.arms) > 0)
	if len(ends) == 0 {
		ends = endsOf(false)
	}
	if len(ends) != 1 {
		return
	}
	for _, o := range []opts{{err: failed}, {err: failed, back: true}} {
		if ps := r.ix.shortest(last, ends[0], o); len(ps) > 0 {
			p := merge(ps)
			r.apply(p)
			r.node[ends[0]] = NodeStatus{Status: StatusDone}
			r.count[ends[0]]++
			return
		}
	}
}

// observe marks what the run's branch events prove, which no route has to
// say: the branch was reached and the arm it took was gone over. It also
// leaves the arms nobody took to skip, which reads the same observation.
func (r *runner) observe() {
	ids := make([]string, 0, len(r.ix.arms))
	for u := range r.ix.arms {
		ids = append(ids, u)
	}
	sort.Strings(ids)
	for _, u := range ids {
		if r.node[u].Status == "" || r.node[u].Status == StatusSkipped {
			r.node[u] = NodeStatus{Status: StatusDone}
		}
		for _, e := range r.ix.out[u] {
			if r.ix.arms[u][e.SourceHandle] && armOf(r.ix.g.Branches[u], e.SourceHandle) {
				if r.edge[e.ID] == "" {
					r.edge[e.ID] = EdgeDone
				}
			}
		}
	}
}

// skip marks the nodes only an untaken arm leads to. A node that both arms
// reach (where they merge again) is not skipped: the run may simply not be
// there yet.
func (r *runner) skip(ended bool) {
	// Which arms of each branching node were taken, over every unique route:
	// a loop's head is passed many times and takes different arms.
	takenBy := map[string]map[string]bool{}
	for _, rt := range r.routes {
		for i := 0; i+1 < len(rt.nodes); i++ {
			u := rt.nodes[i]
			if _, ok := r.ix.g.Branches[u]; !ok {
				continue
			}
			for _, e := range r.ix.out[u] {
				if e.Target == rt.nodes[i+1] && r.taken[e.ID] > 0 {
					if takenBy[u] == nil {
						takenBy[u] = map[string]bool{}
					}
					takenBy[u][e.ID] = true
				}
			}
		}
	}
	for u, seen := range r.ix.arms {
		for _, e := range r.ix.out[u] {
			if seen[e.SourceHandle] && armOf(r.ix.g.Branches[u], e.SourceHandle) {
				if takenBy[u] == nil {
					takenBy[u] = map[string]bool{}
				}
				takenBy[u][e.ID] = true
			}
		}
	}
	ids := make([]string, 0, len(takenBy))
	for u := range takenBy {
		ids = append(ids, u)
	}
	sort.Strings(ids)
	for _, u := range ids {
		if r.ix.guarded(u) && !ended {
			continue
		}
		takenReach := map[string]bool{}
		for _, e := range r.ix.out[u] {
			if takenBy[u][e.ID] {
				takenReach[e.Target] = true
				for k := range r.ix.reachable(e.Target, false) {
					takenReach[k] = true
				}
			}
		}
		for _, e := range r.ix.out[u] {
			if takenBy[u][e.ID] || e.Back() || isErrEdge(e) {
				continue
			}
			if !armOf(r.ix.g.Branches[u], e.SourceHandle) {
				continue
			}
			region := r.ix.reachable(e.Target, false)
			region[e.Target] = true
			for n := range region {
				if takenReach[n] || r.node[n].Status != "" {
					continue
				}
				r.node[n] = NodeStatus{Status: StatusSkipped}
			}
		}
	}
}

func armOf(arms []diagram.Arm, handle string) bool {
	for _, a := range arms {
		if a.Handle == handle {
			return true
		}
	}
	return false
}

// state fills in the badges and lists every node.
func (r *runner) state() State {
	st := State{Nodes: make(map[string]NodeStatus, len(r.ix.order)), Edges: map[string]string{}}
	for _, id := range r.ix.order {
		ns := r.node[id]
		if ns.Status == "" {
			ns.Status = StatusIdle
		}
		n := r.count[id]
		if r.ix.isLoop(id) {
			n = 0
			for _, e := range r.ix.out[id] {
				if e.SourceHandle != "else" {
					n += r.taken[e.ID]
				}
			}
		}
		if n >= 2 && ns.Status != StatusIdle && ns.Status != StatusSkipped {
			ns.Badge = fmt.Sprintf("%d×", n)
		}
		st.Nodes[id] = ns
	}
	for id, s := range r.edge {
		st.Edges[id] = s
	}
	return st
}

// forkArms marks the edge from a fork to every arm that ran. A route is found
// from one source to one target, so the arms after the first are reached from
// the fork without a route of their own passing over their edge.
func (r *runner) forkArms() {
	for _, e := range r.ix.g.Edges {
		if r.ix.node[e.Source].Type != diagram.KindFork || r.node[e.Source].Status == "" {
			continue
		}
		switch r.node[e.Target].Status {
		case "", StatusSkipped:
			continue
		}
		if r.edge[e.ID] == "" {
			r.edge[e.ID] = EdgeDone
			if r.node[e.Target].Status == StatusRunning {
				r.edge[e.ID] = EdgeActive
			}
		}
	}
}
