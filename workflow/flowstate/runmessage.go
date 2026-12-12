package flowstate

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

// Message types of Flowit's run protocol. Flowit is not a dependency: this is
// a reimplementation of its wire shape, so the types, field names and
// validity rules below are a contract to keep in step with it, not an import.
const (
	TypeRunStart   = "run.start"
	TypeNodeStatus = "node.status"
	TypeEdgeStatus = "edge.status"
	TypeRunEnd     = "run.end"
	TypeRunError   = "run.error"
)

// RunMessage is one message of the run stream. Only the fields that belong to
// its type are written (see MarshalJSON); a client that validates messages
// drops anything else.
type RunMessage struct {
	Type     string   `json:"type"`
	RunID    string   `json:"runId"`
	ID       string   `json:"id,omitempty"`
	Status   string   `json:"status,omitempty"`
	Message  string   `json:"message,omitempty"`
	Progress *float64 `json:"progress,omitempty"`
	Handle   string   `json:"handle,omitempty"`
	Value    any      `json:"value,omitempty"`
	Path     []string `json:"path,omitempty"`
}

// MarshalJSON writes only the fields valid for the type. A struct tag cannot
// say this: run.error must write an empty message, node.status must not, and
// a node.output's value is written even when null.
func (m RunMessage) MarshalJSON() ([]byte, error) {
	out := map[string]any{"type": m.Type, "runId": m.RunID}
	switch m.Type {
	case TypeNodeStatus:
		out["id"], out["status"] = m.ID, m.Status
		if m.Message != "" {
			out["message"] = m.Message
		}
		if m.Progress != nil {
			out["progress"] = *m.Progress
		}
		if len(m.Path) > 0 {
			out["path"] = m.Path
		}
	case TypeEdgeStatus:
		out["id"], out["status"] = m.ID, m.Status
		if len(m.Path) > 0 {
			out["path"] = m.Path
		}
	case TypeRunError:
		out["message"] = m.Message
	case TypeRunStart, TypeRunEnd:
	default:
		type plain RunMessage
		return json.Marshal(plain(m))
	}
	return json.Marshal(out)
}

var (
	nodeStatuses = map[string]bool{StatusIdle: true, StatusQueued: true, StatusRunning: true,
		StatusDone: true, StatusWarning: true, StatusError: true, StatusSkipped: true}
	edgeStatuses = map[string]bool{EdgeActive: true, EdgeDone: true, EdgeError: true}
)

// Valid applies the rules a Flowit client applies to an incoming message:
// a run ID, a known type, the type's required fields, a status from the
// type's set, progress within 0..1. A message that fails is dropped by the
// client without a trace, so the server checks before it sends.
func (m RunMessage) Valid() error {
	if m.RunID == "" {
		return errors.New("runId is empty")
	}
	for _, id := range m.Path {
		if id == "" {
			return fmt.Errorf("%s has an empty ID in path", m.Type)
		}
	}
	switch m.Type {
	case TypeRunStart, TypeRunEnd, TypeRunError:
		return nil
	case TypeNodeStatus:
		if m.ID == "" {
			return errors.New("node.status without id")
		}
		if !nodeStatuses[m.Status] {
			return fmt.Errorf("node.status with unknown status %q", m.Status)
		}
		if m.Progress != nil && (*m.Progress < 0 || *m.Progress > 1) {
			return fmt.Errorf("node.status with progress %v outside 0..1", *m.Progress)
		}
	case TypeEdgeStatus:
		if m.ID == "" {
			return errors.New("edge.status without id")
		}
		if !edgeStatuses[m.Status] {
			return fmt.Errorf("edge.status with unknown status %q", m.Status)
		}
	default:
		return fmt.Errorf("unknown message type %q", m.Type)
	}
	return nil
}

// Diff is what a client holding prev needs to hold next: nodes first, then
// edges, each in ID order so a stream reads the same on every run.
//
// A node that was shown and is idle again gets an explicit idle: that is how
// Flowit clears a node, and it is what a restarted run (continueAsNew) looks
// like. A node idle on both sides says nothing, since the client's start
// state already is idle. An edge has no idle status in the protocol, so one
// that lost its status cannot be cleared by a message; the stream's client
// is cleared by run.start on reconnect instead; an active one is moved to done
// so that it does not stay animated. A zero prev is a client that
// shows nothing, which makes Diff(State{}, st) the snapshot to open with.
//
// Badge is not carried: node.status has no field for it.
func Diff(prev, next State, runID string) []RunMessage {
	var out []RunMessage
	ids := make([]string, 0, len(next.Nodes))
	for id := range next.Nodes {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		n, p := next.Nodes[id], prev.Nodes[id]
		ns, ps := n.Status, p.Status
		if ns == "" {
			ns = StatusIdle
		}
		if ps == "" {
			ps = StatusIdle
		}
		if ns == ps && n.Message == p.Message {
			continue
		}
		if ns == StatusIdle && ps == StatusIdle {
			continue
		}
		out = append(out, RunMessage{Type: TypeNodeStatus, RunID: runID, ID: id, Status: ns, Message: n.Message})
	}
	ids = ids[:0]
	for id := range next.Edges {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for id := range prev.Edges {
		if _, ok := next.Edges[id]; !ok {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		s := next.Edges[id]
		if s == "" && prev.Edges[id] == EdgeActive {
			// An edge cannot be cleared, only moved on. Left active it would
			// pulse forever after the run it belonged to is gone, so it ends
			// as done: previous-run edges stay done-coloured until reconnect.
			s = EdgeDone
		}
		if s != "" && s != prev.Edges[id] {
			out = append(out, RunMessage{Type: TypeEdgeStatus, RunID: runID, ID: id, Status: s})
		}
	}
	return out
}
