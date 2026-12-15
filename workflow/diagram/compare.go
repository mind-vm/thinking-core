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

// Edited is a value the diagram offers to edit (data.edits) that differs
// between the two sides. Compare shows only ids and labels, so a threshold
// behind a label without a number ("über Limit") would change the controls and
// leave the review looking unchanged.
type Edited struct {
	ID    string `json:"id"`
	Field string `json:"field"`
	Was   string `json:"was"`
	Now   string `json:"now"`
}

// Changes is what a draft's diagram does to its base's, by node id. Ids are
// numbered per stage and kind (ids.go), not by line, so moving code around
// does not look like a change and a new approval in a stage does.
type Changes struct {
	Added     []NodeRef `json:"added"`
	Removed   []NodeRef `json:"removed"`
	Relabeled []Relabel `json:"relabeled"`
	Edited    []Edited  `json:"edited"`
}

// Compare lists the boxes draft adds to, removes from and renames in base. A
// nil base is "nothing there yet": everything is added. The lists are never
// nil, so a consumer reads [] and not null.
func Compare(base, draft *Graph) Changes {
	out := Changes{Added: []NodeRef{}, Removed: []NodeRef{}, Relabeled: []Relabel{}, Edited: []Edited{}}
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
				out.Edited = append(out.Edited, editedBetween(old, n)...)
			default:
				out.Edited = append(out.Edited, editedBetween(old, n)...)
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

// editedBetween compares the edit values of a node present on both sides. A
// value that exists on one side only (an edit offered then blocked, or the
// reverse) is not a change of value, and is left to the label and id rules.
func editedBetween(old, now *Node) []Edited {
	was := map[string]string{}
	for _, f := range editValues(old) {
		was[f.field] = f.value
	}
	var out []Edited
	for _, f := range editValues(now) {
		if w, ok := was[f.field]; ok && w != f.value {
			out = append(out, Edited{ID: now.ID, Field: f.field, Was: w, Now: f.value})
		}
	}
	return out
}
