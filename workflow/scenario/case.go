package scenario

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// MaxCaseBytes bounds an exported case. A case is meant to be read and
// committed by a person; a file past this is a record nobody will review, and
// refusing it is better than writing a megabyte of production data into a
// repository.
const MaxCaseBytes = 1 << 20

// Case is one ended workflow instance as a replay read it, already redacted:
// everything FromCase needs to write a scenario that answers new code the way
// production was answered. It is plain data so the mapping stays pure and the
// engine, which alone can read the database and the redactor, only fills it.
type Case struct {
	Instance string
	// Replay is the replay the case was exported from, ExportedAt when.
	Replay     string
	ExportedAt time.Time
	// Workflow is id@version, the code the case is to run against.
	Workflow string
	// Draft says the replay ran a draft; Workflow then names the version the
	// instance ran, since a draft has no version to put in a file.
	Draft  bool
	Input  json.RawMessage
	Origin string
	// Start is the instance's creation time, the closest thing to the clock
	// production's Date.now started from that the file can say.
	Start time.Time
	// Calls are the recorded calls in the order they were made, wf.*, sleep
	// and ask already left out: their answers come from signals, children
	// and answers, which the engine's own simulation drives.
	Calls []CaseCall
	// Unrecorded names Sensitive calls the record has no row for. The case has
	// a gap at each until someone writes an answer.
	Unrecorded []string
	Signals    []SignalAnswer
	Approvals  map[string]ApprovalAnswers
	Ask        []AskAnswer
	Children   map[string][]Answer
	// Real is what production did; the case's expectations come from it,
	// because production was right.
	Real RealSide
}

// CaseCall is one recorded call's answer.
type CaseCall struct {
	Name   string
	Result json.RawMessage
	Err    string
	// Marked is a Sensitive Write or Irreversible call: the record holds only
	// that it ran, so the case answers it with null.
	Marked bool
}

// FromCase maps a case to the scenario that replays it. Functions are a
// per-name sequence in call order, not `when:` matches, because the record
// keeps only a hash of each call's arguments.
func FromCase(c Case) *Scenario {
	start := c.Start.UTC()
	s := &Scenario{
		Name:     "case-" + shortID(c.Instance),
		Workflow: c.Workflow,
		Input:    canonJSON(c.Input),
		Origin:   c.Origin,
		Start:    &start,
		Case: &CaseOrigin{
			Instance:   c.Instance,
			Replay:     c.Replay,
			ExportedAt: c.ExportedAt.UTC().Format(time.RFC3339),
		},
	}
	if len(c.Calls) > 0 {
		s.Functions = map[string]FuncAnswer{}
		for _, call := range c.Calls {
			fa := s.Functions[call.Name]
			fa.Sequence = append(fa.Sequence, call.answer())
			s.Functions[call.Name] = fa
		}
	}
	s.Signals = c.Signals
	if len(c.Approvals) > 0 {
		s.Answers.Approvals = c.Approvals
	}
	s.Answers.Ask = c.Ask
	if len(c.Children) > 0 {
		s.Agents = map[string]AgentAnswer{}
		for name, list := range c.Children {
			seq := make([]Answer, len(list))
			for i, a := range list {
				seq[i] = fileAnswer(a)
			}
			s.Agents[name] = AgentAnswer{Sequence: seq}
		}
	}
	s.Expect = c.expect()
	return s
}

func (c CaseCall) answer() Answer {
	if c.Err != "" {
		e := c.Err
		return Answer{Error: &e}
	}
	if c.Marked || len(c.Result) == 0 {
		return Answer{Returns: json.RawMessage("null")}
	}
	return Answer{Returns: canonJSON(c.Result)}
}

// fileAnswer is an answer the file can say. A child that was cut off (a race
// loser, a timeout, a kill) has no file form: the engine's replay holds it
// back with flags a file cannot carry, so here it is an error with the text
// the script was told, and MarshalCase's header names the agent.
func fileAnswer(a Answer) Answer {
	switch {
	case a.Pending:
		why := "the agent had not ended when the instance was killed"
		return Answer{Error: &why}
	case a.Error != nil:
		e := *a.Error
		return Answer{Error: &e}
	case a.Returns != nil:
		return Answer{Returns: canonJSON(a.Returns)}
	}
	return Answer{Returns: json.RawMessage("null")}
}

func cutOff(a Answer) bool { return a.Never || a.Pending || a.Killed }

// expect is what production did. Status is left out for a killed or unended
// instance: killing is an operator's act, not an outcome new code should
// reproduce.
func (c Case) expect() *Expect {
	e := &Expect{}
	switch c.Real.Status {
	case StatusCompleted, StatusFailed:
		e.Status = c.Real.Status
	}
	if c.Real.Status == StatusCompleted && len(c.Real.Output) > 0 {
		e.Output = canonJSON(c.Real.Output)
	}
	// A clipped effect cannot be matched by its arguments; it is matched by
	// name and the number of effects of that name instead.
	byName := map[string]int{}
	for _, ef := range c.Real.Effects {
		byName[ef.Name]++
	}
	e.Effects = []EffectExpect{}
	seenClipped := map[string]bool{}
	for _, ef := range c.Real.Effects {
		var args []json.RawMessage
		if json.Unmarshal(ef.Args, &args) != nil || clipped(args) {
			if !seenClipped[ef.Name] {
				seenClipped[ef.Name] = true
				n := byName[ef.Name]
				e.Effects = append(e.Effects, EffectExpect{CallExpect: CallExpect{Call: ef.Name, Count: &n}})
			}
			continue
		}
		for i := range args {
			args[i] = canonJSON(args[i])
		}
		e.Effects = append(e.Effects, EffectExpect{CallExpect: CallExpect{Call: ef.Name, Args: args}})
	}
	e.Approvals = []ApprovalExpect{}
	for _, a := range c.Real.Approvals {
		if !slices.ContainsFunc(e.Approvals, func(x ApprovalExpect) bool { return x.Call == a.Func }) {
			e.Approvals = append(e.Approvals, ApprovalExpect{Call: a.Func})
		}
	}
	if c.Real.ApprovalsTruncated {
		// The list is the exact set asked; a clipped one is not that set.
		e.Approvals = nil
	}
	return e
}

// clipped says an effect's argument was cut short by the report's clip, which
// leaves a string ending in an ellipsis where the value was.
func clipped(args []json.RawMessage) bool {
	for _, a := range args {
		var s string
		if json.Unmarshal(a, &s) == nil && strings.HasSuffix(s, "…") {
			return true
		}
	}
	return false
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// canonJSON writes raw the way Parse reads a file back: numbers as int64 or
// float64, keys sorted, no spacing. Without it a case would not equal the
// scenario parsed from its own file.
func canonJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return raw
	}
	out, err := json.Marshal(canonValue(v))
	if err != nil {
		return raw
	}
	return out
}

func canonValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		f, _ := x.Float64()
		return f
	case []any:
		for i := range x {
			x[i] = canonValue(x[i])
		}
	case map[string]any:
		for k := range x {
			x[k] = canonValue(x[k])
		}
	}
	return v
}

// MarshalCase writes the case as a scenario file: a header comment, then the
// YAML. The header carries what the file cannot say as fields: that it holds
// production data, which calls it has no answer for, and what is not
// reproduced. A file past MaxCaseBytes is refused.
func MarshalCase(c Case) ([]byte, error) {
	sc := FromCase(c)
	body, err := MarshalCaseScenario(sc)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	for _, l := range c.header(sc) {
		b.WriteString("# " + l + "\n")
	}
	b.Write(body)
	if b.Len() > MaxCaseBytes {
		return nil, fmt.Errorf("the case is %d bytes, over the %d byte limit: replay an instance with a shorter record, or write the case by hand from its report", b.Len(), MaxCaseBytes)
	}
	return b.Bytes(), nil
}

func (c Case) header(sc *Scenario) []string {
	oneLine := func(s string) string { return strings.NewReplacer("\n", " ", "\r", " ").Replace(s) }
	h := []string{
		fmt.Sprintf("Case exported from workflow instance %s (created %s), run it with `workflow simulate`.", oneLine(c.Instance), c.Start.UTC().Format(time.RFC3339)),
		"WARNING: this file contains production data (redacted by the engine's redactor). Review it before committing.",
		"Answers are what production's calls returned, per function in call order; the expectations are what production did.",
	}
	if c.Draft {
		h = append(h, "The replay ran a draft; `workflow:` names the version the instance ran, so point it at the code you want to test.")
	}
	if c.Real.Status != StatusCompleted && c.Real.Status != StatusFailed {
		h = append(h, fmt.Sprintf("The instance ended %s: the case expects no status, since that is not an outcome new code should reproduce.", oneLine(c.Real.Status)))
	}
	if len(c.Unrecorded) > 0 {
		names := make([]string, len(c.Unrecorded))
		for i, n := range c.Unrecorded {
			names[i] = oneLine(n)
		}
		h = append(h, "Sensitive calls the record cannot hold: "+strings.Join(names, ", ")+". The case has a gap at each and fails closed until you answer them under `functions:`.")
	}
	var cut []string
	for _, name := range sortedAgentNames(c.Children) {
		if slices.ContainsFunc(c.Children[name], cutOff) {
			cut = append(cut, oneLine(name))
		}
	}
	if len(cut) > 0 {
		h = append(h, "Children cut off in production (a race lost, a timeout, a kill): "+strings.Join(cut, ", ")+". The file can only say they failed, so a race() over them may behave differently here.")
	}
	h = append(h, "Math.random is not reproduced: the case runs with its own seed, not the one production drew.")
	if len(sc.Expect.Effects) == 0 && len(sc.Expect.Approvals) == 0 && sc.Expect.Status == "" && len(sc.Expect.Output) == 0 {
		h = append(h, "Production left nothing to expect (no effects, approvals or output).")
	}
	return h
}

func sortedAgentNames(m map[string][]Answer) []string {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// MarshalCaseScenario writes a scenario as block-style YAML in the field order
// of the struct, without a header. It goes through the JSON form, which already is the file format
// (every custom type marshals the way it parses), so the two cannot drift.
func MarshalCaseScenario(sc *Scenario) ([]byte, error) {
	j, err := json.Marshal(sc)
	if err != nil {
		return nil, err
	}
	var root yaml.Node
	if err := yaml.Unmarshal(j, &root); err != nil {
		return nil, err
	}
	doc := root.Content[0]
	// `stages` has no omitempty (an empty list must survive a stored scenario),
	// so an unchecked one marshals as null; here it only adds noise.
	if ex := mapValue(doc, "expect"); ex != nil {
		dropNullKey(ex, "stages")
		// omitempty drops a non-nil empty list, which is exactly the "none
		// happened" expectation the case wants to keep.
		if sc.Expect.Effects != nil && len(sc.Expect.Effects) == 0 {
			addEmptyList(ex, "effects")
		}
		if sc.Expect.Approvals != nil && len(sc.Expect.Approvals) == 0 {
			addEmptyList(ex, "approvals")
		}
	}
	// An unset block is a struct, which omitempty does not drop.
	dropEmptyKey(doc, "answers")
	tidy(doc)
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func mapValue(n *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return nil
}

func dropNullKey(n *yaml.Node, key string) {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key && n.Content[i+1].ShortTag() == "!!null" {
			n.Content = slices.Delete(n.Content, i, i+2)
			return
		}
	}
}

func dropEmptyKey(n *yaml.Node, key string) {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if v := n.Content[i+1]; n.Content[i].Value == key && v.Kind == yaml.MappingNode && len(v.Content) == 0 {
			n.Content = slices.Delete(n.Content, i, i+2)
			return
		}
	}
}

func addEmptyList(n *yaml.Node, key string) {
	n.Content = append(n.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq", Style: yaml.FlowStyle})
}

// tidy turns the flow, double-quoted tree JSON parses to into block style and
// lets the encoder quote only what would otherwise read as another type.
func tidy(n *yaml.Node) {
	switch n.Kind {
	case yaml.MappingNode, yaml.SequenceNode:
		if len(n.Content) > 0 {
			n.Style = 0
		}
	case yaml.ScalarNode:
		if n.ShortTag() == "!!str" {
			n.Style = 0
		}
	}
	for _, c := range n.Content {
		tidy(c)
	}
}
