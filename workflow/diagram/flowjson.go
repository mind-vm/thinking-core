package diagram

// Position is Flowit's node position. The engine leaves it at 0,0 on
// purpose: Flowit lays the graph out, guided by Layout.
type Position struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// Layout holds the hints Flowit's auto layout accepts: Rank is the level
// (longest path from the start, loops ignored), Order the arm within it.
type Layout struct {
	Rank  int `json:"rank"`
	Order int `json:"order"`
}

// Node is one box. Type is one of the kinds in kind* below.
type Node struct {
	ID       string         `json:"id"`
	Type     string         `json:"type"`
	Position Position       `json:"position"`
	Data     map[string]any `json:"data"`
	Layout   *Layout        `json:"layout,omitempty"`
}

// Edge connects a source handle to a target handle; Label is set only where a
// condition is shown on the line.
type Edge struct {
	ID           string `json:"id"`
	Source       string `json:"source"`
	SourceHandle string `json:"sourceHandle"`
	Target       string `json:"target"`
	TargetHandle string `json:"targetHandle"`
	Label        string `json:"label,omitempty"`

	// back marks the edge that closes a loop. Rank ignores it, and a
	// consumer replaying a path must not take it for forward progress.
	back bool
}

// Back reports whether the edge closes a loop.
func (e Edge) Back() bool { return e.back }

// Doc is the FlowJSON document (version 1).
type Doc struct {
	Version int    `json:"version"`
	Nodes   []Node `json:"nodes"`
	Edges   []Edge `json:"edges"`
}

// Meta says which code a diagram was derived from. Flowit's schema allows no
// foreign fields at the root, so this travels beside the document.
type Meta struct {
	Workflow       string   `json:"workflow"`
	Version        int      `json:"version"`
	CodeHash       string   `json:"code_hash"`
	DiagramVersion int      `json:"diagram_version"`
	Warnings       []string `json:"warnings,omitempty"`
}

// Envelope is what the engine serves: Meta beside the FlowJSON document.
type Envelope struct {
	Meta    Meta `json:"meta"`
	Diagram Doc  `json:"diagram"`
}

// Envelope wraps the document for serving. The caller knows the workflow,
// its version and the hash of the code; the graph knows only the code.
func (g *Graph) Envelope(m Meta) Envelope {
	m.DiagramVersion = DiagramVersion
	if len(g.Warnings) > 0 {
		m.Warnings = append([]string(nil), g.Warnings...)
	}
	// Non-nil slices: an empty list must reach the consumer as [], not null.
	d := Doc{Version: 1, Nodes: make([]Node, 0, len(g.Nodes)), Edges: make([]Edge, 0, len(g.Edges))}
	for _, n := range g.Nodes {
		d.Nodes = append(d.Nodes, *n)
	}
	for _, e := range g.Edges {
		d.Edges = append(d.Edges, *e)
	}
	return Envelope{Meta: m, Diagram: d}
}
