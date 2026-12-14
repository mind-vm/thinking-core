package scenario

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func calls(names ...string) []CallEntry {
	var out []CallEntry
	for i, n := range names {
		out = append(out, CallEntry{Index: i, Name: n, Source: "pack", Verdict: VerdictAllow})
	}
	return out
}

func mail(to string) json.RawMessage { return json.RawMessage(`["` + to + `"]`) }

func TestDiff_IdenticalSides(t *testing.T) {
	real := RealSide{
		Status: "completed", Output: json.RawMessage(`{"b":1,"a":"x"}`),
		Calls:     []string{"lookup", "sendMail"},
		Effects:   []RealEffect{{Name: "sendMail", Args: mail("a@x")}},
		Approvals: []RealApproval{{Func: "sendMail", Status: "approved"}},
		Agents:    map[string]int{"helper": 1},
	}
	res := Result{
		Status: StatusCompleted, Output: json.RawMessage(`{"a":"x","b":1}`),
		Calls:     calls("lookup", "sendMail"),
		Effects:   []EffectEntry{{Name: "sendMail", Outbox: true, Args: []json.RawMessage{json.RawMessage(`"a@x"`)}}},
		Approvals: []ApprovalEntry{{Call: "sendMail", Answer: "approved"}},
		Agents:    []AgentEntry{{Name: "helper"}},
	}
	d := Diff(real, res)
	if !d.CallsSame || d.FirstCallDifference != nil || d.CallCounts != nil || d.Agents != nil {
		t.Errorf("calls/agents differ: %+v", d)
	}
	if d.OutputSame == nil || !*d.OutputSame {
		t.Errorf("output not the same: %v", d.OutputSame)
	}
	if len(d.Effects.OnlyReal)+len(d.Effects.OnlyShadow) != 0 {
		t.Errorf("effects differ: %+v", d.Effects)
	}
	if d.Status.Real != "completed" || d.Status.Shadow != StatusCompleted {
		t.Errorf("status %+v", d.Status)
	}
}

func TestDiff_FirstCallDifferenceAndCounts(t *testing.T) {
	d := Diff(RealSide{Status: "completed", Calls: []string{"a", "b", "c", "c"}}, Result{Calls: calls("a", "x", "c")})
	if d.CallsSame {
		t.Fatal("calls same")
	}
	if got := d.FirstCallDifference; got == nil || *got != (CallDifference{Index: 1, Real: "b", Shadow: "x"}) {
		t.Errorf("first = %+v", got)
	}
	want := []CountDifference{{"b", 1, 0}, {"c", 2, 1}, {"x", 0, 1}}
	if !reflect.DeepEqual(d.CallCounts, want) {
		t.Errorf("counts = %+v, want %+v", d.CallCounts, want)
	}
	// A side that simply ends earlier differs at the first missing call.
	d = Diff(RealSide{Calls: []string{"a", "b"}}, Result{Calls: calls("a")})
	if d.FirstCallDifference == nil || d.FirstCallDifference.Shadow != "" || d.FirstCallDifference.Real != "b" {
		t.Errorf("first = %+v", d.FirstCallDifference)
	}
}

func TestDiff_EffectsMatchByNameAndArguments(t *testing.T) {
	real := RealSide{Effects: []RealEffect{{Name: "sendMail", Args: mail("a@x")}, {Name: "sendMail", Args: mail("both@x")}}}
	res := Result{Effects: []EffectEntry{
		{Name: "sendMail", Outbox: true, Args: []json.RawMessage{json.RawMessage(`"b@x"`)}},
		{Name: "sendMail", Outbox: true, Args: []json.RawMessage{json.RawMessage(`"both@x"`)}},
		// A plain simulated write has no counterpart in the outbox.
		{Name: "countWrite", Outbox: false},
		// A child's effect is not the instance's own.
		{Name: "sendMail", Outbox: true, Agent: "kid", Args: []json.RawMessage{json.RawMessage(`"k@x"`)}},
	}}
	d := Diff(real, res)
	if len(d.Effects.OnlyReal) != 1 || string(d.Effects.OnlyReal[0].Args) != `["a@x"]` {
		t.Errorf("only_real = %+v", d.Effects.OnlyReal)
	}
	if len(d.Effects.OnlyShadow) != 1 || string(d.Effects.OnlyShadow[0].Args) != `["b@x"]` {
		t.Errorf("only_shadow = %+v", d.Effects.OnlyShadow)
	}
}

func TestDiff_EffectMultiset(t *testing.T) {
	real := RealSide{Effects: []RealEffect{{Name: "m", Args: mail("a")}, {Name: "m", Args: mail("a")}}}
	res := Result{Effects: []EffectEntry{{Name: "m", Outbox: true, Args: []json.RawMessage{json.RawMessage(`"a"`)}}}}
	d := Diff(real, res)
	if len(d.Effects.OnlyReal) != 1 || len(d.Effects.OnlyShadow) != 0 {
		t.Errorf("effects = %+v", d.Effects)
	}
}

func TestDiff_IncompleteRealSideDoesNotCompareOutput(t *testing.T) {
	d := Diff(RealSide{Status: "waiting", Incomplete: true, Output: json.RawMessage(`"x"`)}, Result{Status: StatusCompleted, Answer: "y"})
	if !d.Incomplete || d.OutputSame != nil {
		t.Errorf("incomplete=%v output_same=%v", d.Incomplete, d.OutputSame)
	}
}

func TestDiff_AgentAnswerIsComparedAsAString(t *testing.T) {
	d := Diff(RealSide{Status: "completed", Output: json.RawMessage(`"done"`)}, Result{Answer: "done"})
	if d.OutputSame == nil || !*d.OutputSame {
		t.Errorf("output_same = %v", d.OutputSame)
	}
	d = Diff(RealSide{Status: "completed", Output: json.RawMessage(`"done"`)}, Result{Answer: "other"})
	if d.OutputSame == nil || *d.OutputSame {
		t.Errorf("output_same = %v", d.OutputSame)
	}
}

func TestDiff_EmptySides(t *testing.T) {
	d := Diff(RealSide{}, Result{})
	if !d.CallsSame || d.FirstCallDifference != nil || d.OutputSame != nil {
		t.Errorf("%+v", d)
	}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	// Lists a consumer indexes are lists, never null.
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	eff := m["effects"].(map[string]any)
	if eff["only_real"] == nil || eff["only_shadow"] == nil {
		t.Errorf("effects not lists: %s", b)
	}
}

func TestDiff_ApprovalsAndAgentCounts(t *testing.T) {
	d := Diff(RealSide{Approvals: []RealApproval{{Func: "pay", Status: "denied"}}, Agents: map[string]int{"a": 2}},
		Result{Approvals: []ApprovalEntry{{Call: "pay"}}, Agents: []AgentEntry{{Name: "a"}, {Name: "b"}}})
	if len(d.Approvals.Real) != 1 || d.Approvals.Real[0].Status != "denied" || len(d.Approvals.Shadow) != 1 || d.Approvals.Shadow[0].Func != "pay" {
		t.Errorf("approvals = %+v", d.Approvals)
	}
	want := []CountDifference{{"a", 2, 1}, {"b", 0, 1}}
	if !reflect.DeepEqual(d.Agents, want) {
		t.Errorf("agents = %+v", d.Agents)
	}
}

func TestDiff_TruncatedRealEffectsAndApprovalsComparePrefixOnly(t *testing.T) {
	real := RealSide{
		Effects: []RealEffect{{Name: "m", Args: mail("a")}}, EffectsTruncated: true,
		Approvals: []RealApproval{{Func: "p", Status: "approved"}}, ApprovalsTruncated: true,
	}
	res := Result{
		Effects:   []EffectEntry{{Name: "m", Outbox: true, Args: []json.RawMessage{json.RawMessage(`"a"`)}}, {Name: "m", Outbox: true, Args: []json.RawMessage{json.RawMessage(`"later"`)}}},
		Approvals: []ApprovalEntry{{Call: "p"}, {Call: "q"}},
	}
	d := Diff(real, res)
	if len(d.Effects.OnlyShadow) != 0 || len(d.Effects.OnlyReal) != 0 {
		t.Errorf("effects past the clip were compared: %+v", d.Effects)
	}
	if len(d.Approvals.Shadow) != 1 {
		t.Errorf("approvals = %+v", d.Approvals)
	}
}

func TestDiff_OnlyRecordedCallsCount(t *testing.T) {
	res := Result{Calls: []CallEntry{
		{Name: "ok", Source: "pack", Verdict: VerdictAllow},
		{Name: "denied", Source: "pack", Verdict: "deny"},
		{Name: "gap", Source: "missing", Verdict: "gap"},
		{Name: "secret", Source: "pack", Verdict: VerdictAllow, Class: "read", Sensitive: true},
		{Name: "secretWrite", Source: "pack", Verdict: VerdictAllow, Class: "write", Sensitive: true},
	}}
	d := Diff(RealSide{Calls: []string{"ok", "secretWrite"}}, res)
	if !d.CallsSame {
		t.Errorf("calls differ: %+v", d.FirstCallDifference)
	}
}

// A "same" over a truncated list is not a "same" over the instance; the
// diff has to say which parts it compared only in part.
func TestDiff_LimitedNamesTheTruncatedParts(t *testing.T) {
	d := Diff(RealSide{Status: StatusCompleted, CallsTruncated: true, EffectsTruncated: true, LaterTurnsIgnored: true}, Result{Status: StatusCompleted})
	if got := strings.Join(d.Limited, ","); got != "calls,effects,later_turns" {
		t.Errorf("limited = %q", got)
	}
	if d := Diff(RealSide{Status: StatusCompleted}, Result{Status: StatusCompleted}); d.Limited != nil {
		t.Errorf("full real side marked limited: %v", d.Limited)
	}
}
