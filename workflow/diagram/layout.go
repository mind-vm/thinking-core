package diagram

// assignRanks sets Layout.Rank to the longest path from the start, ignoring
// the edges that close loops. Flowit places by level, and the longest path
// keeps a node to the right of everything that must happen before it, so a
// branch that rejoins later sits after its longest arm, not beside it.
func (g *Graph) assignRanks() {
	idx := map[string]int{}
	for i, n := range g.Nodes {
		idx[n.ID] = i
	}
	indeg := make([]int, len(g.Nodes))
	out := make([][]int, len(g.Nodes))
	for _, e := range g.Edges {
		if e.back {
			continue
		}
		s, t := idx[e.Source], idx[e.Target]
		out[s] = append(out[s], t)
		indeg[t]++
	}
	rank := make([]int, len(g.Nodes))
	var queue []int
	for i := range g.Nodes {
		if indeg[i] == 0 {
			queue = append(queue, i)
		}
	}
	for len(queue) > 0 {
		i := queue[0]
		queue = queue[1:]
		for _, t := range out[i] {
			if rank[i]+1 > rank[t] {
				rank[t] = rank[i] + 1
			}
			if indeg[t]--; indeg[t] == 0 {
				queue = append(queue, t)
			}
		}
	}
	for i, n := range g.Nodes {
		n.Layout.Rank = rank[i]
	}
}
