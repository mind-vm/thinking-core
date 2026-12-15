// Package diagram derives the picture of a workflow from its code
// (Fachkonzept §20): the AST of the script, parsed by the parser the sandbox
// runs it with, becomes a graph of typed nodes and edges.
//
// It is pure. It reads no definition store, no clock and no host, so the same
// code always yields the same diagram, and a diagram can never show anything
// the script does not do. It does not depend on Flowit either: Doc, Node and
// Edge are small types with the field names of Flowit's FlowJSON, and a test
// holds the output against a copy of Flowit's JSON schema.
//
// Handles are fixed: "in" and "out"; "approved" and "rejected" on an approval;
// "when:<label>" and "else" on a branch; and "error" (label "bei Fehler"), the
// edge from every node that can fail inside a try with a non-empty catch to
// what the catch does. A consumer replaying a path takes "error" when the next
// visited node is in the catch.
package diagram

import (
	"encoding/json"
	"strings"
)

// DiagramVersion is the version of the envelope and of the node, handle and
// ID conventions in this package. A consumer that stored IDs or handles
// (coverage, live state) must not read a diagram of another version.
const DiagramVersion = 1

// AgentInfo is what the diagram knows about an agent the script calls; the
// description comes from the pinned agent definition, never from the script.
//
// Output is the pinned definition's output_schema, as stored. Only the
// Blueprint reads it, to name the output pins of the agent's node; it changes
// nothing in the diagram, and the engine enforces no schema because of it.
type AgentInfo struct {
	Description string
	Output      json.RawMessage
}

// Options tells the generator which names are effects. Pack functions need no
// list: see kindOf. A call it cannot name is a plain call and ends up in a
// "Verarbeitung" box: guessing that something is a mail or an approval would
// invent a step.
type Options struct {
	// Agents are the agents the workflow declares (CheckWorkflow needs the
	// same set, and Generate refuses what it refuses).
	Agents map[string]AgentInfo
	// Effects are the pack functions that act on the outside world; they
	// become effect nodes, drawn as an action.
	Effects map[string]bool
}

// Pos is a position in author coordinates: line 1 is the first line of the
// workflow's own code, the column is what goja's parser counts (1-based, in
// bytes), so a position taken from the runtime is comparable as it is.
type Pos struct{ Line, Col int }

func (p Pos) less(q Pos) bool {
	return p.Line < q.Line || (p.Line == q.Line && p.Col < q.Col)
}

// Src is the place of a node in the code, in author coordinates; the end is
// exclusive. Columns are 1-based and count UTF-8 bytes, not characters, exactly
// as the goja runtime reports a call's position, so a site from a run and a
// node's src are comparable without conversion (a test pins this with text
// outside ASCII before a call).
type Src struct {
	Line    int `json:"line"`
	Col     int `json:"col"`
	EndLine int `json:"end_line"`
	EndCol  int `json:"end_col"`
}

// Arm names one way out of a branching node, for consumers that replay a
// path through the graph (live state, coverage).
type Arm struct {
	Handle string
	Label  string
}

// The node kinds, fixed by Fachkonzept §20.5: each becomes its own Flowit
// node type later.
const (
	kindStage    = "stage"
	kindAgent    = "agent"
	kindApproval = "approval"
	kindBranch   = "branch"
	kindFork     = "fork"
	kindJoin     = "join"
	kindWait     = "wait"
	kindEffect   = "effect"
	kindEnd      = "end"
	kindCode     = "code"
)

// Exported names of the node kinds, for consumers that replay a run over the
// graph (live state, coverage) and must tell a step from a branch.
const (
	KindStage    = kindStage
	KindAgent    = kindAgent
	KindApproval = kindApproval
	KindBranch   = kindBranch
	KindFork     = kindFork
	KindJoin     = kindJoin
	KindWait     = kindWait
	KindEffect   = kindEffect
	KindEnd      = kindEnd
	KindCode     = kindCode
)

// JoinOf is the join that closes a fork. The two are numbered together per
// stage (ordinal), and an ID cannot contain "/fork:" in its stage segment
// (escapeID), so the pairing needs no table that restore() would have to keep
// in step.
func (g *Graph) JoinOf(fork string) (string, bool) {
	stage, n, ok := strings.Cut(fork, "/fork:")
	if !ok {
		return "", false
	}
	j := stage + "/join:" + n
	for _, x := range g.Nodes {
		if x.ID == j {
			return j, true
		}
	}
	return "", false
}

// Graph is a generated diagram plus what is needed to find a node again from
// a position in the code.
type Graph struct {
	Nodes []*Node
	Edges []*Edge
	// Branches lists the ways out of every branch and approval node.
	Branches map[string][]Arm
	Warnings []string

	// sites and starts are what Apply splices by: where each offered edit's
	// value sits, and where each node starts, both in bytes of the author's
	// code.
	sites  map[string]*editSite
	starts map[string]int
	scan   *editScan

	anchors []anchor
	whens   []when
	opaque  []span
	codes   []codeSpan
}
