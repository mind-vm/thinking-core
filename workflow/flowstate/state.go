// Package flowstate turns what an instance (or a set of simulated runs) did
// into the status of the nodes and edges of its diagram, in the shape of
// Flowit's status plugin (setStatuses): a node has a status, a message and a
// badge, an edge has a status.
//
// It is pure. Events come in as plain values, decoupled from the store, and
// the diagram is the generator's graph, so the same events over the same graph
// always give the same state, and nothing here can show a node the diagram
// does not have.
//
// The diagram has no record of which way a branch went: `when()` is not gated
// (ADR-0029). What a run did is therefore read off the gated calls it made and
// the path between them; see replay.
package flowstate

// Node statuses, the names of Flowit's status plugin. "idle" is listed
// explicitly in a snapshot: it is what tells the client to clear a node it
// showed earlier.
const (
	StatusIdle    = "idle"
	StatusQueued  = "queued"
	StatusRunning = "running"
	StatusDone    = "done"
	StatusWarning = "warning"
	StatusError   = "error"
	StatusSkipped = "skipped"
)

// Edge statuses.
const (
	EdgeActive = "active"
	EdgeDone   = "done"
	EdgeError  = "error"
)

// NodeStatus is one node's state. Empty fields are left out of the JSON:
// Flowit reads a missing message as "none".
type NodeStatus struct {
	Status  string `json:"status,omitempty"`
	Message string `json:"message,omitempty"`
	Badge   string `json:"badge,omitempty"`
}

// State is the snapshot of one run over one diagram. Nodes lists every node of
// the diagram (idle ones too); Edges lists only edges that have a status.
// CodeHash names the code the IDs belong to: a client must not apply a state
// to a diagram of another hash.
type State struct {
	CodeHash string                `json:"code_hash"`
	Nodes    map[string]NodeStatus `json:"nodes"`
	Edges    map[string]string     `json:"edges"`
}
