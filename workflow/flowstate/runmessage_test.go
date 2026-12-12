package flowstate

import (
	"encoding/json"
	"reflect"
	"testing"
)

func f64(v float64) *float64 { return &v }

func TestRunMessageValid(t *testing.T) {
	good := []RunMessage{
		{Type: TypeRunStart, RunID: "r"},
		{Type: TypeRunEnd, RunID: "r"},
		{Type: TypeRunError, RunID: "r"}, // an empty text is allowed
		{Type: TypeNodeStatus, RunID: "r", ID: "a", Status: StatusIdle},
		{Type: TypeNodeStatus, RunID: "r", ID: "a", Status: StatusSkipped, Progress: f64(0), Path: []string{"s"}},
		{Type: TypeNodeStatus, RunID: "r", ID: "a", Status: StatusDone, Progress: f64(1)},
		{Type: TypeEdgeStatus, RunID: "r", ID: "e", Status: EdgeActive},
	}
	for _, m := range good {
		if err := m.Valid(); err != nil {
			t.Errorf("%+v: %v", m, err)
		}
	}
	bad := map[string]RunMessage{
		"no run":          {Type: TypeRunStart},
		"unknown type":    {Type: "x", RunID: "r"},
		"node no id":      {Type: TypeNodeStatus, RunID: "r", Status: StatusDone},
		"node bad status": {Type: TypeNodeStatus, RunID: "r", ID: "a", Status: "active"},
		"node no status":  {Type: TypeNodeStatus, RunID: "r", ID: "a"},
		"progress high":   {Type: TypeNodeStatus, RunID: "r", ID: "a", Status: StatusDone, Progress: f64(1.5)},
		"progress low":    {Type: TypeNodeStatus, RunID: "r", ID: "a", Status: StatusDone, Progress: f64(-0.1)},
		"empty path id":   {Type: TypeNodeStatus, RunID: "r", ID: "a", Status: StatusDone, Path: []string{""}},
		"edge idle":       {Type: TypeEdgeStatus, RunID: "r", ID: "e", Status: StatusIdle},
		"edge running":    {Type: TypeEdgeStatus, RunID: "r", ID: "e", Status: StatusRunning},
		"edge no id":      {Type: TypeEdgeStatus, RunID: "r", Status: EdgeDone},
	}
	for name, m := range bad {
		if m.Valid() == nil {
			t.Errorf("%s: accepted %+v", name, m)
		}
	}
}

// Only the fields of the type are written: a stray Status on run.start would
// otherwise reach a client that validates strictly.
func TestRunMessageMarshalWritesOnlyTheTypesFields(t *testing.T) {
	cases := []struct {
		m    RunMessage
		want string
	}{
		{RunMessage{Type: TypeRunStart, RunID: "r", ID: "x", Status: "done", Message: "m"}, `{"runId":"r","type":"run.start"}`},
		{RunMessage{Type: TypeNodeStatus, RunID: "r", ID: "a", Status: "done", Handle: "h"}, `{"id":"a","runId":"r","status":"done","type":"node.status"}`},
		{RunMessage{Type: TypeNodeStatus, RunID: "r", ID: "a", Status: "running", Message: "m", Progress: f64(0.5)}, `{"id":"a","message":"m","progress":0.5,"runId":"r","status":"running","type":"node.status"}`},
		{RunMessage{Type: TypeEdgeStatus, RunID: "r", ID: "e", Status: "done", Message: "m"}, `{"id":"e","runId":"r","status":"done","type":"edge.status"}`},
		{RunMessage{Type: TypeRunError, RunID: "r"}, `{"message":"","runId":"r","type":"run.error"}`},
	}
	for _, c := range cases {
		b, err := json.Marshal(c.m)
		if err != nil || string(b) != c.want {
			t.Errorf("got %s (%v), want %s", b, err, c.want)
		}
	}
}

func st(nodes map[string]NodeStatus, edges map[string]string) State {
	return State{Nodes: nodes, Edges: edges}
}

func TestDiff(t *testing.T) {
	idle := map[string]NodeStatus{"a": {Status: StatusIdle}, "b": {}}
	// The opening snapshot leaves idle nodes out: the client starts idle.
	first := st(map[string]NodeStatus{"a": {Status: StatusDone}, "b": {Status: StatusIdle}, "c": {Status: StatusRunning, Message: "wartet"}},
		map[string]string{"e1": EdgeDone, "e2": EdgeActive})
	got := Diff(State{}, first, "r")
	want := []RunMessage{
		{Type: TypeNodeStatus, RunID: "r", ID: "a", Status: StatusDone},
		{Type: TypeNodeStatus, RunID: "r", ID: "c", Status: StatusRunning, Message: "wartet"},
		{Type: TypeEdgeStatus, RunID: "r", ID: "e1", Status: EdgeDone},
		{Type: TypeEdgeStatus, RunID: "r", ID: "e2", Status: EdgeActive},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("snapshot = %+v", got)
	}
	if d := Diff(first, first, "r"); len(d) != 0 {
		t.Errorf("unchanged state sent %+v", d)
	}
	if d := Diff(State{}, st(idle, nil), "r"); len(d) != 0 {
		t.Errorf("idle nodes sent %+v", d)
	}

	// A change of status or of message alone is sent; an edge moving on too.
	next := st(map[string]NodeStatus{"a": {Status: StatusDone}, "b": {}, "c": {Status: StatusRunning, Message: "wartet auf X"}},
		map[string]string{"e1": EdgeDone, "e2": EdgeDone})
	got = Diff(first, next, "r")
	want = []RunMessage{
		{Type: TypeNodeStatus, RunID: "r", ID: "c", Status: StatusRunning, Message: "wartet auf X"},
		{Type: TypeEdgeStatus, RunID: "r", ID: "e2", Status: EdgeDone},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("step = %+v", got)
	}

	// Back to idle (a new run of the instance): an explicit idle clears the
	// node. An edge that lost its status cannot be expressed and is not sent.
	got = Diff(next, st(map[string]NodeStatus{"a": {Status: StatusIdle}, "b": {}, "c": {Status: StatusIdle}}, nil), "r")
	want = []RunMessage{
		{Type: TypeNodeStatus, RunID: "r", ID: "a", Status: StatusIdle},
		{Type: TypeNodeStatus, RunID: "r", ID: "c", Status: StatusIdle},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("reset = %+v", got)
	}

	// Whatever Diff emits is valid, over every combination of statuses.
	// An edge that lost its status has no valid message and sends none.
	if d := Diff(st(nil, map[string]string{"e": EdgeDone}), st(nil, map[string]string{"e": ""}), "r"); len(d) != 0 {
		t.Errorf("edge without status sent %+v", d)
	}
	// ... except an active one, which is finished rather than left running.
	for _, next := range []State{st(nil, map[string]string{"e": ""}), st(nil, nil)} {
		d := Diff(st(nil, map[string]string{"e": EdgeActive}), next, "r")
		if len(d) != 1 || d[0].ID != "e" || d[0].Status != EdgeDone {
			t.Errorf("lost active edge sent %+v", d)
		}
	}
	all := []string{"", StatusIdle, StatusQueued, StatusRunning, StatusDone, StatusWarning, StatusError, StatusSkipped}
	for _, p := range all {
		for _, n := range all {
			for _, m := range Diff(st(map[string]NodeStatus{"x": {Status: p}}, map[string]string{"e": ""}),
				st(map[string]NodeStatus{"x": {Status: n}}, map[string]string{"e": ""}), "r") {
				if err := m.Valid(); err != nil {
					t.Errorf("%q -> %q: %v", p, n, err)
				}
			}
		}
	}
}
