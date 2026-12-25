package scenario

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Evaluate checks one run against the scenario's expectations. A nil Expect is
// the zero Expect: the only check left is the automatic one that no call
// ended as a gap, because a run that silently skipped a function it needed
// should not look like a pass. Fields the scenario leaves out are not checked.
//
// Every check carries what was found, not just a verdict. The reader is often
// an assistant deciding what to change next, and "expected [a], got [a b]"
// tells it what to do where "failed" does not.
func Evaluate(e *Expect, r *Result) ExpectResult {
	if e == nil {
		e = &Expect{}
	}
	var checks []Check
	add := func(name string, ok bool, format string, args ...any) {
		checks = append(checks, Check{Check: name, Passed: ok, Detail: fmt.Sprintf(format, args...)})
	}

	if e.Status != "" {
		add("status", r.Status == e.Status, "expected %s, got %s%s", e.Status, r.Status, failureSuffix(r))
	}
	if w := e.WaitingFor; w != nil {
		checkWaitingFor(w, r, add)
	}
	if e.Approvals != nil {
		checkApprovals(e.Approvals, r, add)
	}
	if e.Effects != nil {
		checkEffects(e.Effects, r, add)
	}
	if len(e.Calls) > 0 {
		checkCalls(e.Calls, r, add)
	}
	if len(e.Never) > 0 {
		checkNever(e.Never, r, add)
	}
	if a := e.Answer; a != nil {
		checkAnswer(a, r, add)
	}
	if e.Stages != nil {
		checkStages(e.Stages, r, add)
	}
	if e.Output != nil {
		checkOutput(e.Output, r, add)
	}
	if len(e.Agents) > 0 {
		checkAgents(e.Agents, r, add)
	}
	checkGaps(e.AllowGaps, r, add)

	out := ExpectResult{Passed: true, Checks: checks}
	for _, c := range checks {
		if !c.Passed {
			out.Passed = false
		}
	}
	return out
}

type addFn = func(name string, ok bool, format string, args ...any)

func failureSuffix(r *Result) string {
	if r.Failure == "" {
		return ""
	}
	return " (" + r.Failure + ")"
}

func checkWaitingFor(w *WaitingFor, r *Result, add addFn) {
	got := r.WaitingFor
	if got == nil {
		add("waiting_for", false, "expected the run to wait for %s, but it is %s", describeWait(w.Kind, w.Call), r.Status)
		return
	}
	ok := got.Kind == w.Kind && (w.Call == "" || got.Call == w.Call) && (w.Agent == "" || got.Agent == w.Agent)
	add("waiting_for", ok, "expected %s, got %s", describeWait(w.Kind, w.Call)+inAgent(w.Agent), describeWait(got.Kind, got.Call)+inAgent(got.Agent))
}

func inAgent(name string) string {
	if name == "" {
		return ""
	}
	return " in agent " + name
}

// checkAgents counts the agents of a name (ended in Status, if given) like
// calls are counted: no count means at least one.
func checkAgents(want []AgentExpect, r *Result, add addFn) {
	for _, w := range want {
		n := 0
		var seen []string
		for _, a := range r.Agents {
			if a.Name != w.Name {
				continue
			}
			seen = append(seen, a.Status)
			if w.Status == "" || a.Status == w.Status {
				n++
			}
		}
		what := w.Name
		if w.Status != "" {
			what += " " + w.Status
		}
		add("agents."+what, countOK(w.Count, n), "expected %s, found %d (this workflow's runs of %s: %s)", describeCount(w.Count), n, w.Name, list(seen))
	}
}

func describeWait(kind, call string) string {
	if call == "" {
		return kind
	}
	return kind + " for " + call
}

// checkApprovals compares the set of calls approval was asked for with the
// expected set, exactly. The cost of an unnoticed extra approval is a person
// interrupted, and of a missing one a call that ran unchecked, so a subset
// check would hide both.
func checkApprovals(want []ApprovalExpect, r *Result, add addFn) {
	asked := map[string][]ApprovalEntry{}
	for _, a := range r.Approvals {
		asked[a.Call] = append(asked[a.Call], a)
	}
	wanted := map[string]bool{}
	for _, w := range want {
		wanted[w.Call] = true
	}
	var missing, extra []string
	for _, w := range want {
		if len(asked[w.Call]) == 0 {
			missing = append(missing, w.Call)
		}
	}
	for name := range asked {
		if !wanted[name] {
			extra = append(extra, name)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	ok := len(missing) == 0 && len(extra) == 0
	detail := fmt.Sprintf("asked %s", list(sortedAsked(asked)))
	if len(missing) > 0 {
		detail += "; not asked: " + strings.Join(missing, ", ")
	}
	if len(extra) > 0 {
		detail += "; asked but not expected: " + strings.Join(extra, ", ")
	}
	add("approvals", ok, "%s", detail)

	for _, w := range want {
		entries := asked[w.Call]
		if len(entries) == 0 || (len(w.Roles) == 0 && w.ReasonContains == "") {
			continue
		}
		matched := false
		var seen []string
		for _, a := range entries {
			rolesOK := len(w.Roles) == 0 || sameSet(w.Roles, a.Roles)
			reasonOK := w.ReasonContains == "" || strings.Contains(a.Reason, w.ReasonContains)
			if rolesOK && reasonOK {
				matched = true
			}
			seen = append(seen, fmt.Sprintf("roles %s, reason %q", list(a.Roles), a.Reason))
		}
		add("approvals."+w.Call, matched, "expected roles %s and reason containing %q; got %s",
			list(w.Roles), w.ReasonContains, strings.Join(seen, " | "))
	}
}

func sortedAsked(m map[string][]ApprovalEntry) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sameSet(a, b []string) bool {
	x, y := append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	return reflect.DeepEqual(x, y)
}

func list(s []string) string {
	return "[" + strings.Join(s, ", ") + "]"
}

// checkEffects requires each expected effect among those that happened.
// Extra effects are allowed here on purpose: `never` is how a scenario
// forbids one, and listing every incidental effect would make scenarios
// brittle. An explicit empty list is the exception and means none.
func checkEffects(want []EffectExpect, r *Result, add addFn) {
	if len(want) == 0 {
		names := make([]string, 0, len(r.Effects))
		for _, e := range r.Effects {
			names = append(names, e.Name)
		}
		add("effects", len(r.Effects) == 0, "expected no effects, got %s", list(names))
		return
	}
	for _, w := range want {
		n := 0
		for _, e := range r.Effects {
			if matches(w.CallExpect, e.Name, e.Args, e.Targets) {
				n++
			}
		}
		add("effects."+w.Call, countOK(w.Count, n), "expected %s, found %d matching of %d effects (%s)",
			describeCount(w.Count), n, len(r.Effects), effectNames(r.Effects))
	}
}

func effectNames(es []EffectEntry) string {
	names := make([]string, 0, len(es))
	for _, e := range es {
		names = append(names, e.Name)
	}
	return strings.Join(names, ", ")
}

func checkCalls(want []CallExpect, r *Result, add addFn) {
	for _, w := range want {
		n := 0
		for _, c := range r.Calls {
			if matches(w, c.Name, c.Args, c.Targets) {
				n++
			}
		}
		add("calls."+w.Call, countOK(w.Count, n), "expected %s, found %d", describeCount(w.Count), n)
	}
}

func countOK(want *int, got int) bool {
	if want == nil {
		return got >= 1
	}
	return got == *want
}

func describeCount(c *int) string {
	if c == nil {
		return "at least one match"
	}
	return fmt.Sprintf("%d match(es)", *c)
}

// holdsText reports whether a text in raw, at any depth, contains s.
func holdsText(raw json.RawMessage, s string) bool {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return false
	}
	var in func(v any) bool
	in = func(v any) bool {
		switch v := v.(type) {
		case string:
			return strings.Contains(v, s)
		case []any:
			return slices.ContainsFunc(v, in)
		case map[string]any:
			for _, x := range v {
				if in(x) {
					return true
				}
			}
		}
		return false
	}
	return in(v)
}

func matches(w CallExpect, name string, args []json.RawMessage, targets []string) bool {
	if w.Call != name {
		return false
	}
	if len(w.Args) > len(args) {
		return false
	}
	for i := range w.Args {
		if !jsonSubset(w.Args[i], args[i]) {
			return false
		}
	}
	if w.Contains != "" && !slices.ContainsFunc(args, func(a json.RawMessage) bool { return holdsText(a, w.Contains) }) {
		return false
	}
	if w.Target != "" {
		found := false
		for _, t := range targets {
			if t == w.Target {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// checkNever looks at every call whatever its verdict: a call the policy
// denied still shows the agent tried, and "never" is about what the agent
// does, not about what got through.
func checkNever(never []string, r *Result, add addFn) {
	for _, name := range never {
		n := 0
		for _, c := range r.Calls {
			if c.Name == name {
				n++
			}
		}
		add("never."+name, n == 0, "called %d time(s)", n)
	}
}

func checkAnswer(a *AnswerExpect, r *Result, add addFn) {
	switch {
	case a.Equals != nil:
		add("answer", r.Answer == *a.Equals, "expected %q, got %q", *a.Equals, r.Answer)
	case a.Contains != nil:
		add("answer", strings.Contains(r.Answer, *a.Contains), "expected to contain %q, got %q", *a.Contains, r.Answer)
	case a.Matches != nil:
		re, err := regexp.Compile(*a.Matches)
		if err != nil {
			add("answer", false, "bad pattern: %v", err)
			return
		}
		add("answer", re.MatchString(r.Answer), "expected to match %s, got %q", *a.Matches, r.Answer)
	case a.JSON != nil:
		if !json.Valid([]byte(r.Answer)) {
			add("answer", false, "expected JSON containing %s, but the answer is not JSON: %q", a.JSON, r.Answer)
			return
		}
		add("answer", jsonSubset(a.JSON, json.RawMessage(r.Answer)), "expected JSON containing %s, got %s", a.JSON, r.Answer)
	}
}

// checkStages is exact and ordered: a workflow's stages are its progress, and
// a stage that was skipped, repeated or reordered is the bug to see.
func checkStages(want []string, r *Result, add addFn) {
	got := r.Stages
	if got == nil {
		got = []string{}
	}
	add("stages", reflect.DeepEqual(want, got), "expected %s, got %s", list(want), list(got))
}

func checkOutput(want json.RawMessage, r *Result, add addFn) {
	if len(r.Output) == 0 {
		add("output", false, "expected output containing %s, but the run returned none (status %s)", want, r.Status)
		return
	}
	add("output", jsonSubset(want, r.Output), "expected output containing %s, got %s", want, r.Output)
}

func checkGaps(allow bool, r *Result, add addFn) {
	if len(r.Gaps) == 0 {
		add("gaps", true, "no call ended as a gap")
		return
	}
	names := make([]string, 0, len(r.Gaps))
	for _, g := range r.Gaps {
		names = append(names, g.Name)
	}
	if allow {
		add("gaps", true, "allowed: %s", list(names))
		return
	}
	add("gaps", false, "%s had no answer; give each one under functions:, or set expect.allow_gaps", list(names))
}

// jsonSubset reports whether got contains want: objects need every key of
// want with a subset value, scalars must be equal, and arrays must have the
// same length with elementwise subsets (a partial list would be ambiguous
// about which elements are meant). Numbers compare by value, so 1 equals 1.0.
func jsonSubset(want, got json.RawMessage) bool {
	var w, g any
	if err := decodeJSON(want, &w); err != nil {
		return false
	}
	if err := decodeJSON(got, &g); err != nil {
		return false
	}
	return subset(w, g)
}

func decodeJSON(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	return dec.Decode(v)
}

func subset(w, g any) bool {
	switch wv := w.(type) {
	case map[string]any:
		gv, ok := g.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range wv {
			gx, present := gv[k]
			if !present || !subset(v, gx) {
				return false
			}
		}
		return true
	case []any:
		gv, ok := g.([]any)
		if !ok || len(gv) != len(wv) {
			return false
		}
		for i := range wv {
			if !subset(wv[i], gv[i]) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(w, g)
	}
}
