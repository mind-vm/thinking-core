package diagram

import "fmt"

// invariants returns what is wrong with a generated graph, as a list. They
// hold for every script the check accepts, so the fuzz test and every shape
// test hold the graph to them.
func invariants(g *Graph) []string {
	var bad []string
	byID := map[string]*Node{}
	for _, n := range g.Nodes {
		if byID[n.ID] != nil {
			bad = append(bad, "duplicate node "+n.ID)
		}
		byID[n.ID] = n
	}
	seen := map[string]bool{}
	out := map[string][]string{}
	has := map[string]bool{}
	for _, e := range g.Edges {
		if seen[e.ID] {
			bad = append(bad, "duplicate edge "+e.ID)
		}
		seen[e.ID] = true
		if byID[e.Source] == nil || byID[e.Target] == nil {
			bad = append(bad, "dangling edge "+e.ID)
			continue
		}
		out[e.Source] = append(out[e.Source], e.Target)
		has[e.Source+"\x00"+e.SourceHandle] = true
	}
	for id, arms := range g.Branches {
		if byID[id] == nil {
			bad = append(bad, "stale branches of "+id)
		}
		for _, a := range arms {
			if !has[id+"\x00"+a.Handle] {
				bad = append(bad, fmt.Sprintf("arm %s of %s leads nowhere", a.Handle, id))
			}
		}
	}
	if len(g.Nodes) == 0 {
		return append(bad, "no nodes")
	}
	reach := map[string]bool{g.Nodes[0].ID: true}
	queue := []string{g.Nodes[0].ID}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		for _, t := range out[id] {
			if !reach[t] {
				reach[t] = true
				queue = append(queue, t)
			}
		}
	}
	ends := 0
	for _, n := range g.Nodes {
		if !reach[n.ID] {
			bad = append(bad, "unreachable "+n.ID)
		}
		if n.Type == kindEnd {
			ends++
		}
	}
	if ends == 0 {
		bad = append(bad, "no end")
	}
	return bad
}
