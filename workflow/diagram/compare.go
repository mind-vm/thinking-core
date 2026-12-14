package diagram

// NodeRef names a box of a diagram.
type NodeRef struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Label string `json:"label"`
}

// Relabel is a box that exists on both sides under another label.
type Relabel struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Was  string `json:"was"`
	Now  string `json:"now"`
}

// Changes is what a draft's diagram does to its base's, by node id. Ids are
// numbered per stage and kind (ids.go), not by line, so moving code around
// does not look like a change and a new approval in a stage does.
type Changes struct {
	Added     []NodeRef `json:"added"`
	Removed   []NodeRef `json:"removed"`
	Relabeled []Relabel `json:"relabeled"`
}

// Compare lists the boxes draft adds to, removes from and renames in base. A
// nil base is "nothing there yet": everything is added. The lists are never
// nil, so a consumer reads [] and not null.
func Compare(base, draft *Graph) Changes {
	out := Changes{Added: []NodeRef{}, Removed: []NodeRef{}, Relabeled: []Relabel{}}
	was := map[string]*Node{}
	if base != nil {
		for _, n := range base.Nodes {
			was[n.ID] = n
		}
	}
	now := map[string]bool{}
	if draft != nil {
		for _, n := range draft.Nodes {
			now[n.ID] = true
			old, ok := was[n.ID]
			switch {
			case !ok:
				out.Added = append(out.Added, ref(n))
			case labelOf(old) != labelOf(n):
				out.Relabeled = append(out.Relabeled, Relabel{ID: n.ID, Type: n.Type, Was: labelOf(old), Now: labelOf(n)})
			}
		}
	}
	if base != nil {
		for _, n := range base.Nodes {
			if !now[n.ID] {
				out.Removed = append(out.Removed, ref(n))
			}
		}
	}
	return out
}

func labelOf(n *Node) string {
	s, _ := n.Data["label"].(string)
	return s
}

func ref(n *Node) NodeRef { return NodeRef{ID: n.ID, Type: n.Type, Label: labelOf(n)} }
