package scenario

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
)

// Bounds on what the real side of a diff carries. A long-lived instance can
// have thousands of calls; the diff is a summary of where a replay parted from
// it, not a second copy of its history.
const (
	MaxRealCalls     = 500
	MaxRealEffects   = 200
	MaxRealApprovals = 200
	MaxRealOutput    = 64 << 10
)

// RealSide is what the real instance did, as the engine snapshots it when a
// shadow run is queued (already redacted). Calls are the instance's own call
// names in the order it made them; a child's calls are not here, its start is
// counted in Agents.
type RealSide struct {
	// Status is the instance's status: completed, failed, killed, or one that
	// is not an end (running, waiting, ...), which sets Incomplete.
	Status string `json:"status"`
	// Incomplete is true when the instance had not ended. Its output, calls and
	// effects are what it had so far, so a difference is not yet a regression.
	Incomplete bool `json:"incomplete,omitempty"`
	// Output is the workflow's output, or the agent's final answer as a JSON
	// string. Absent when there is none or it was too large to keep.
	Output          json.RawMessage `json:"output,omitempty"`
	OutputTruncated bool            `json:"output_truncated,omitempty"`
	// Calls are the calls that reached an answer source, which is what the
	// call cache records: denied, invalid and waiting calls are not in it, and
	// a Sensitive call that is not a Write or Irreversible one is never stored.
	Calls            []string       `json:"calls"`
	CallsTruncated   bool           `json:"calls_truncated,omitempty"`
	Effects          []RealEffect   `json:"effects"`
	EffectsTruncated bool           `json:"effects_truncated,omitempty"`
	Approvals        []RealApproval `json:"approvals"`
	// ApprovalsTruncated, like the others, makes Diff compare only as many
	// shadow entries as the clipped real list holds.
	ApprovalsTruncated bool `json:"approvals_truncated,omitempty"`
	// LaterTurnsIgnored: an agent instance that was messaged again after its
	// first answer. The replay is one turn, so only the first is snapshotted.
	LaterTurnsIgnored bool `json:"later_turns_ignored,omitempty"`
	// Agents counts the children it started by definition id.
	Agents map[string]int `json:"agents"`
}

// RealEffect is an outbox intent of the real instance: Args is the JSON array
// of the call's arguments.
type RealEffect struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

// RealApproval is an approval the real instance asked, with how it ended
// (pending, approved, denied, expired, abandoned).
type RealApproval struct {
	Func   string `json:"func"`
	Status string `json:"status"`
}

// ShadowDiff says where a shadow run parted from the real instance it
// replayed. A shadow run replays the real model and real reads, so a
// difference is a difference in what the new definition does, which is what a
// person deciding to publish it wants to see; it is not a verdict.
type ShadowDiff struct {
	Status StatusDiff `json:"status"`
	// Incomplete: the real instance had not ended, so its outcome is partial.
	Incomplete bool `json:"incomplete,omitempty"`
	// Limited names the parts of the real side that were cut short (calls,
	// effects, approvals, output, later turns). Without it a reader would take
	// "same" over a truncated list for "same" over the whole instance.
	Limited []string `json:"limited,omitempty"`
	// OutputSame is absent when the outputs were not comparable (the real one
	// was incomplete, missing or too large).
	OutputSame *bool `json:"output_same,omitempty"`
	CallsSame  bool  `json:"calls_same"`
	// FirstCallDifference is the first position where the call names part;
	// an empty name is a side that had no call there.
	FirstCallDifference *CallDifference `json:"first_call_difference,omitempty"`
	// CallCounts are the names whose number of calls differs, however the two
	// sides ordered them.
	CallCounts []CountDifference `json:"call_counts,omitempty"`
	Effects    EffectDiff        `json:"effects"`
	Approvals  ApprovalDiff      `json:"approvals"`
	Agents     []CountDifference `json:"agents,omitempty"`
}

type StatusDiff struct {
	Real   string `json:"real"`
	Shadow string `json:"shadow"`
}

type CallDifference struct {
	Index  int    `json:"index"`
	Real   string `json:"real"`
	Shadow string `json:"shadow"`
}

type CountDifference struct {
	Name   string `json:"name"`
	Real   int    `json:"real"`
	Shadow int    `json:"shadow"`
}

// EffectDiff lists the effects only one side made, matched by name and
// canonical arguments: two mails to different people are two effects, not one.
type EffectDiff struct {
	OnlyReal   []RealEffect `json:"only_real"`
	OnlyShadow []RealEffect `json:"only_shadow"`
}

// ApprovalDiff lists each side's approvals: the real ones with their final
// status, the shadow ones with the answer the scenario gave ("" is unanswered).
type ApprovalDiff struct {
	Real   []RealApproval `json:"real"`
	Shadow []RealApproval `json:"shadow"`
}

// Diff compares the real instance with one shadow result. It is pure: both
// inputs are what the engine already redacted, so redaction cannot make two
// equal values differ.
func Diff(real RealSide, res Result) ShadowDiff {
	d := ShadowDiff{
		Status:     StatusDiff{Real: real.Status, Shadow: res.Status},
		Incomplete: real.Incomplete,
		Effects:    EffectDiff{OnlyReal: []RealEffect{}, OnlyShadow: []RealEffect{}},
		Approvals:  ApprovalDiff{Real: []RealApproval{}, Shadow: []RealApproval{}},
	}
	for _, l := range []struct {
		on   bool
		name string
	}{
		{real.CallsTruncated, "calls"},
		{real.EffectsTruncated, "effects"},
		{real.ApprovalsTruncated, "approvals"},
		{real.OutputTruncated, "output"},
		{real.LaterTurnsIgnored, "later_turns"},
	} {
		if l.on {
			d.Limited = append(d.Limited, l.name)
		}
	}

	if !real.Incomplete && len(real.Output) > 0 && !real.OutputTruncated {
		same := bytes.Equal(canonicalJSON(real.Output), canonicalJSON(shadowOutput(res)))
		d.OutputSame = &same
	}

	// The same rule as the real side's: a call counts when it reached an answer
	// source. A denied, invalid, waiting or unanswered (gap) call never reached
	// the call cache on the real side, and a Sensitive call that is not a Write
	// or Irreversible one is never recorded there, so counting either here
	// would report a difference the engine itself does not see.
	var shadowCalls []string
	for _, c := range res.Calls {
		if c.Agent == "" && callRecorded(c) {
			shadowCalls = append(shadowCalls, c.Name)
		}
	}
	realCalls := real.Calls
	if real.CallsTruncated && len(shadowCalls) > len(realCalls) {
		// The real side was clipped; the rest of the shadow's calls have
		// nothing to be compared with.
		shadowCalls = shadowCalls[:len(realCalls)]
	}
	d.CallsSame = slices.Equal(realCalls, shadowCalls)
	for i := 0; i < max(len(realCalls), len(shadowCalls)); i++ {
		var r, s string
		if i < len(realCalls) {
			r = realCalls[i]
		}
		if i < len(shadowCalls) {
			s = shadowCalls[i]
		}
		if r != s {
			d.FirstCallDifference = &CallDifference{Index: i, Real: r, Shadow: s}
			break
		}
	}
	d.CallCounts = countDiff(countOf(realCalls), countOf(shadowCalls))

	// Only outbox effects are on the real side, so the shadow's plain simulated
	// Writes (which the real instance recorded as calls, not intents) are not
	// compared with it.
	var shadowEffects []RealEffect
	for _, e := range res.Effects {
		if e.Agent != "" || !e.Outbox {
			continue
		}
		args, _ := json.Marshal(e.Args)
		if e.Args == nil {
			args = []byte("[]")
		}
		shadowEffects = append(shadowEffects, RealEffect{Name: e.Name, Args: args})
	}
	if real.EffectsTruncated && len(shadowEffects) > len(real.Effects) {
		shadowEffects = shadowEffects[:len(real.Effects)]
	}
	d.Effects.OnlyReal, d.Effects.OnlyShadow = effectDiff(real.Effects, shadowEffects)

	d.Approvals.Real = append(d.Approvals.Real, real.Approvals...)
	for _, a := range res.Approvals {
		if a.Agent == "" {
			d.Approvals.Shadow = append(d.Approvals.Shadow, RealApproval{Func: a.Call, Status: a.Answer})
		}
	}
	if real.ApprovalsTruncated && len(d.Approvals.Shadow) > len(d.Approvals.Real) {
		d.Approvals.Shadow = d.Approvals.Shadow[:len(d.Approvals.Real)]
	}

	shadowAgents := map[string]int{}
	for _, a := range res.Agents {
		shadowAgents[a.Name]++
	}
	d.Agents = countDiff(real.Agents, shadowAgents)
	return d
}

func callRecorded(c CallEntry) bool {
	switch c.Source {
	case "real", "pack", "scenario", "recorded":
	default:
		return false
	}
	switch c.Verdict {
	case VerdictAllow, "approved", "granted":
	default:
		return false
	}
	return !c.Sensitive || c.Class == "write" || c.Class == "irreversible"
}

func shadowOutput(res Result) json.RawMessage {
	if len(res.Output) > 0 {
		return res.Output
	}
	b, _ := json.Marshal(res.Answer)
	return b
}

func effectKey(e RealEffect) string { return e.Name + "\x00" + string(canonicalJSON(e.Args)) }

// effectDiff matches as a multiset: two identical mails are two effects, and a
// replay that sends one of them leaves one only on the real side.
func effectDiff(real, shadow []RealEffect) (onlyReal, onlyShadow []RealEffect) {
	onlyReal, onlyShadow = []RealEffect{}, []RealEffect{}
	left := map[string]int{}
	for _, e := range shadow {
		left[effectKey(e)]++
	}
	for _, e := range real {
		k := effectKey(e)
		if left[k] > 0 {
			left[k]--
			continue
		}
		onlyReal = append(onlyReal, RealEffect{Name: e.Name, Args: canonicalJSON(e.Args)})
	}
	seen := map[string]int{}
	for _, e := range real {
		seen[effectKey(e)]++
	}
	for _, e := range shadow {
		k := effectKey(e)
		if seen[k] > 0 {
			seen[k]--
			continue
		}
		onlyShadow = append(onlyShadow, RealEffect{Name: e.Name, Args: canonicalJSON(e.Args)})
	}
	return onlyReal, onlyShadow
}

func countOf(names []string) map[string]int {
	m := map[string]int{}
	for _, n := range names {
		m[n]++
	}
	return m
}

func countDiff(real, shadow map[string]int) []CountDifference {
	names := map[string]bool{}
	for n := range real {
		names[n] = true
	}
	for n := range shadow {
		names[n] = true
	}
	var out []CountDifference
	for n := range names {
		if real[n] != shadow[n] {
			out = append(out, CountDifference{Name: n, Real: real[n], Shadow: shadow[n]})
		}
	}
	slices.SortFunc(out, func(a, b CountDifference) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// canonicalJSON re-encodes a value with sorted keys and numbers kept as
// written, so two spellings of one value compare equal. A value that is not
// JSON is returned as it came.
func canonicalJSON(raw json.RawMessage) json.RawMessage {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return raw
	}
	b, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return b
}
