package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentloopmem"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/pgstore"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// reportClip bounds every value the report copies out of a run (a call's
// result and arguments, a transcript line, a world value). A scenario that
// reads a large file would otherwise make the report as large as the file for
// every run, and the report is read by an assistant whose context is not free.
const reportClip = 8 << 10

// callID is a call's identity within a run, the same pair the call cache keys
// by.
type callID struct {
	seq   int64
	index int
}

// callEvent is what the gate said about one call, from its "call" event. It
// is the only source for calls that never reached the handler stage (invalid,
// denied, declined, waiting for a person), which is why the report is built
// from events and merely joined with what the observer saw.
type callEvent struct {
	name, class, verdict, errText, source string
	targets                               []string
	cached                                bool
	// sites are the call's positions as the gate reported them, innermost
	// first; the recorder maps them to author coordinates when it builds the
	// report, because only it knows whether the run is a workflow.
	sites [][2]int
}

// callSeen is what the observer and the policy saw of a call: its full
// arguments, and for an executed call its result. The events carry both
// clipped to 300 bytes, which is not enough to assert on.
type callSeen struct {
	args      []json.RawMessage
	result    json.RawMessage
	hasResult bool
}

// simRecorder is the one object that watches a simulated run. It is the
// gate's observer (results of executed calls), the policy's wrapper
// (arguments of calls that were held or refused), the event sink (verdicts and
// sources), and the taint check's history, so the taint check reads the same
// results the report shows. A real run keeps those results in Postgres; a
// simulation has no database and must not pretend to.
type simRecorder struct {
	mu     sync.Mutex
	steps  *agentloopmem.StepStore
	events map[callID]callEvent
	order  []callID
	seen   map[callID]*callSeen
	// sensitive marks the calls whose arguments are never kept.
	sensitive map[callID]bool
	// taint is every non-sensitive result of an executed call, in execution
	// order, which is what pack_calls holds for the engine.
	taint []pgstore.CallResult
	// specs and known are what the sandboxes of this run offered, for gap
	// reasons and for the typo check.
	specs map[string]sandbox.FuncSpec
	known map[string]bool
	// shadow says the run is a shadow run, where a Read or External function
	// is a gap for a reason a normal simulation never has.
	shadow bool
	// authorCode is the workflow's own code when this recorder watches a
	// workflow run; sites are then in the wrapped script and are mapped back.
	// Empty for an agent run, whose script is the model's and is reported raw.
	authorCode string
	// foreign is what a third party started the simulated run with, as the
	// engine's agents.foreign_input would hold it.
	foreign []string
	// recorded are the calls a replay answered from the instance's record.
	recorded map[callID]bool
}

var (
	_ sandbox.CallObserver = (*simRecorder)(nil)
	_ taintHistory         = (*simRecorder)(nil)
)

func newSimRecorder(steps *agentloopmem.StepStore) *simRecorder {
	return &simRecorder{
		steps:     steps,
		events:    map[callID]callEvent{},
		seen:      map[callID]*callSeen{},
		sensitive: map[callID]bool{},
		specs:     map[string]sandbox.FuncSpec{},
		known:     map[string]bool{},
	}
}

// absorb takes over what another recorder's sandboxes offered, so that a
// scenario's functions: key used only by a child is not a typo.
func (r *simRecorder) absorb(o *simRecorder) {
	o.mu.Lock()
	specs, known := o.specs, o.known
	o.mu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, v := range specs {
		r.specs[k] = v
	}
	for k := range known {
		r.known[k] = true
	}
}

// Before never answers: simulating is the gate's own handler stage, and an
// observer that answered would be the fail-open seam ADR-0025 rejects.
func (r *simRecorder) Before(context.Context, sandbox.Call) (any, bool, error) {
	return nil, false, nil
}

// After sees every call that ran its handler stage, simulated or not. A call
// answered from the replay cache never gets here, so a script re-run after an
// approval is recorded once.
func (r *simRecorder) After(_ context.Context, c sandbox.Call, result any, err error) error {
	if c.Sensitive {
		// The same rule as the call cache: a secret in a result must not
		// outlive the call, in the report or in the taint history.
		return nil
	}
	raw := marshalResult(result)
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.slot(callID{c.Session.Seq, c.Index})
	s.args = rawArgs(c.Args)
	s.result, s.hasResult = raw, true
	if err == nil && c.Session.Seq > 0 {
		r.taint = append(r.taint, pgstore.CallResult{Name: c.Name, Result: raw})
	}
	return nil
}

// markRecorded makes the report name the record, not the scenario, as the
// source of an answer the replay's Simulator gave.
func (r *simRecorder) markRecorded(c sandbox.Call) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.recorded == nil {
		r.recorded = map[callID]bool{}
	}
	r.recorded[callID{c.Session.Seq, c.Index}] = true
}

func (r *simRecorder) slot(id callID) *callSeen {
	s := r.seen[id]
	if s == nil {
		s = &callSeen{}
		r.seen[id] = s
	}
	return s
}

// wrapPolicy records the arguments of every call the policy is asked about,
// then lets the policy decide. A call that is denied or waits for approval
// never reaches After, and its arguments are exactly what a reader of the
// report wants to see.
func (r *simRecorder) wrapPolicy(inner sandbox.Policy) sandbox.Policy {
	return sandbox.PolicyFunc(func(ctx context.Context, c sandbox.Call) sandbox.Decision {
		if !c.Sensitive {
			r.mu.Lock()
			r.slot(callID{c.Session.Seq, c.Index}).args = rawArgs(c.Args)
			r.mu.Unlock()
		} else {
			r.mu.Lock()
			r.sensitive[callID{c.Session.Seq, c.Index}] = true
			r.mu.Unlock()
		}
		return inner.Decide(ctx, c)
	})
}

// wrapBuilder notes which functions each built sandbox offers.
func (r *simRecorder) wrapBuilder(b agentloop.SandboxBuilder) agentloop.SandboxBuilder {
	return recBuilder{SandboxBuilder: b, rec: r}
}

type recBuilder struct {
	agentloop.SandboxBuilder
	rec *simRecorder
}

func (b recBuilder) Build(ctx context.Context, sess agentloop.Session, scope agentloop.Scope, onEvent sandbox.OnEvent) (*sandbox.Sandbox, func(), error) {
	sb, cleanup, err := b.SandboxBuilder.Build(ctx, sess, scope, onEvent)
	if err == nil {
		b.rec.mu.Lock()
		for _, sp := range sb.Specs() {
			b.rec.specs[sp.Name] = sp
			b.rec.known[sp.Name] = true
		}
		b.rec.mu.Unlock()
	}
	return sb, cleanup, err
}

// onEvent is the StepRequest's event sink. Only the gate's call events matter.
func (r *simRecorder) onEvent(ev agentloop.RunEvent) {
	if ev.Type != "sandbox_event" || ev.Args["kind"] != string(sandbox.EventCall) {
		return
	}
	p, _ := ev.Args["payload"].(map[string]any)
	if p == nil {
		return
	}
	id := callID{seq: asInt64(p["seq"]), index: int(asInt64(p["index"]))}
	ce := callEvent{
		name:    asString(p["name"]),
		class:   asString(p["class"]),
		verdict: asString(p["verdict"]),
		errText: asString(p["error"]),
		source:  asString(p["simulated"]),
		targets: asStrings(p["targets"]),
	}
	ce.cached, _ = p["cached"].(bool)
	ce.sites = asSites(p["sites"])

	r.mu.Lock()
	defer r.mu.Unlock()
	r.known[ce.name] = true
	prev, exists := r.events[id]
	// A script that waited is re-run from the top and its earlier calls come
	// back from the cache: the first account of a call stands. Only the call
	// that waited (verdict "suspended") has a later, final event to replace it.
	if exists && ce.cached && prev.verdict != "suspended" {
		return
	}
	if !exists {
		r.order = append(r.order, id)
	}
	r.events[id] = ce
}

// CallResults is taintHistory: the newest results first, of the named
// functions, as pack_calls would answer.
func (r *simRecorder) CallResults(_ context.Context, _ string, names []string, limit int) ([]pgstore.CallResult, error) {
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []pgstore.CallResult{}
	for i := len(r.taint) - 1; i >= 0 && len(out) < limit; i-- {
		if want[r.taint[i].Name] {
			out = append(out, r.taint[i])
		}
	}
	return out, nil
}

// HumanTexts is taintHistory: what a person wrote into the session, read from
// the same steps the engine's query reads (user and resume).
func (r *simRecorder) HumanTexts(_ context.Context, session string) ([]string, error) {
	out := []string{}
	for _, s := range r.steps.All(session) {
		if s.StepType == "user" || s.StepType == "resume" {
			out = append(out, s.Content)
		}
	}
	return out, nil
}

// ReviewEdits is taintHistory: the fields the scenario's answers changed, read
// from the steps that hold the question and the answer.
func (r *simRecorder) ReviewEdits(_ context.Context, session string) ([]pgstore.ReviewEdit, error) {
	out := []pgstore.ReviewEdit{}
	var shown map[string]json.RawMessage
	var confirm []string
	for _, s := range r.steps.All(session) {
		switch s.StepType {
		case agentloop.StepTypeSuspend:
			var a struct{ Suspension sandbox.Suspension }
			var p workflowApprovalPayload
			shown = nil
			if json.Unmarshal(s.ToolArgs, &a) == nil && json.Unmarshal(a.Suspension.Payload, &p) == nil && p.Review {
				_ = json.Unmarshal(p.Args, &shown)
				confirm = p.Confirm
			}
		case agentloop.StepTypeResume:
			var a struct{ Value reviewAnswer }
			if shown == nil || json.Unmarshal(s.ToolArgs, &a) != nil || !a.Value.Approved {
				continue
			}
			for name, v := range a.Value.Edits {
				out = append(out, pgstore.ReviewEdit{Shown: shown[name], Edited: v})
			}
			for _, name := range confirm {
				v, changed := a.Value.Edits[name]
				if !changed {
					v = shown[name]
				}
				out = append(out, pgstore.ReviewEdit{Shown: shown[name], Edited: v, Confirmed: true})
			}
			shown = nil
		}
	}
	return out, nil
}

// ForeignInputs is taintHistory: the start input of a webhook-origin run.
func (r *simRecorder) ForeignInputs(context.Context, string) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.foreign...), nil
}

// report is what the recorder contributes to a Result: the calls, the effects
// among them and the gaps. isEffect says whether a function is an engine
// Effect (delivered through the outbox in production).
func (r *simRecorder) report(isEffect func(string) bool) (calls []scenario.CallEntry, effects []scenario.EffectEntry, gaps []scenario.Gap) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := append([]callID(nil), r.order...)
	sort.Slice(ids, func(i, j int) bool {
		if ids[i].seq != ids[j].seq {
			return ids[i].seq < ids[j].seq
		}
		return ids[i].index < ids[j].index
	})
	for _, id := range ids {
		ev := r.events[id]
		e := scenario.CallEntry{
			Seq: int(id.seq), Index: id.index, Name: ev.name, Class: ev.class,
			Targets: ev.targets, Verdict: ev.verdict, Source: ev.source, Error: ev.errText,
		}
		if r.recorded[id] && e.Source == "scenario" {
			e.Source = "recorded"
		}
		sites := ev.sites
		if r.authorCode != "" {
			sites = AuthorSites(r.authorCode, sites)
		}
		if len(sites) > 0 {
			e.Line, e.Col, e.Sites = sites[0][0], sites[0][1], sites
		}
		e.Sensitive = r.sensitive[id]
		if s := r.seen[id]; s != nil {
			e.Args = clipArgs(s.args)
			if s.hasResult && ev.errText == "" {
				e.Result, e.ResultTruncated = clipRaw(s.result)
			}
		}
		if ev.source == "missing" {
			e.Verdict = "gap"
			gaps = append(gaps, scenario.Gap{Name: ev.name, Seq: int(id.seq), Index: id.index, Why: r.gapWhy(ev.name)})
		}
		calls = append(calls, e)

		// An effect is a call that really would have left the system: the
		// handler stage answered it (not a gap, not an error) and the gate let
		// it through.
		// wf.stage and wf.continueAsNew are Writes to the instance's own record,
		// which production stages and a rolled-back phase takes back; they
		// never leave the system, and listing them would make expect.effects: []
		// mean "no stage()" for a workflow.
		if answered(ev) && !strings.HasPrefix(ev.name, "wf.") && (ev.class == sandbox.Write.String() || ev.class == sandbox.Irreversible.String() || isEffect(ev.name)) {
			args := e.Args
			if args == nil {
				args = []json.RawMessage{}
			}
			effects = append(effects, scenario.EffectEntry{
				Name: ev.name, Class: ev.class, Args: args, Targets: ev.targets, Outbox: isEffect(ev.name),
			})
		}
	}
	return calls, effects, gaps
}

// stages are the names the script passed to stage(), in the order it reached
// them. A stage is a gated call, so it comes from the same events as every
// other call: one that was refused or never ran is not a stage reached.
func (r *simRecorder) stages() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]callID, 0, len(r.order))
	for _, id := range r.order {
		if r.events[id].name == "wf.stage" && answered(r.events[id]) {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool {
		if ids[i].seq != ids[j].seq {
			return ids[i].seq < ids[j].seq
		}
		return ids[i].index < ids[j].index
	})
	var out []string
	for _, id := range ids {
		if s := r.seen[id]; s != nil && len(s.args) > 0 {
			var name string
			if json.Unmarshal(s.args[0], &name) == nil {
				out = append(out, name)
			}
		}
	}
	return out
}

func answered(ev callEvent) bool {
	switch ev.source {
	case "scenario", "pack", "real", "recorded":
	default:
		return false
	}
	if ev.errText != "" {
		return false
	}
	switch ev.verdict {
	case "allow", "approved", "granted":
		return true
	}
	return false
}

// gapWhy says what to put under functions:, in the author's terms and not the
// model's: the model is never told it is being tested.
func (r *simRecorder) gapWhy(name string) string {
	sp, ok := r.specs[name]
	if r.shadow && ok && (sp.Class == sandbox.Read || sp.Class == sandbox.External) {
		if sp.Shadow == "" {
			return name + " is not declared safe to run for real in a shadow run; answer it under functions: or have the host declare it (sandbox.DeclareShadow)"
		}
		if sp.Class == sandbox.External {
			return name + " is headed for a host this shadow run does not name; list the host under shadow.hosts (the tenant must allow it too) or answer it under functions:"
		}
	}
	switch {
	case ok && sp.NoSimulation != "":
		return sp.NoSimulation + "; answer it under functions:"
	case ok && sp.Simulate != nil:
		return "its built-in simulation has no answer for these arguments; answer it under functions:"
	}
	return name + " has no simulation; answer it under functions:"
}

// unknownNames are the keys a scenario uses for functions that no sandbox of
// the run offered, sorted. A typo would otherwise leave an answer unused and
// the real function a gap, which reads as a missing feature, not a misspelling.
func (r *simRecorder) unknownNames(sc *scenario.Scenario) (unknown, known []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.known) == 0 {
		return nil, nil
	}
	seen := map[string]bool{}
	check := func(name string) {
		if !r.known[name] && !seen[name] {
			seen[name] = true
			unknown = append(unknown, name)
		}
	}
	for name := range sc.Functions {
		check(name)
	}
	for name := range sc.Answers.Approvals {
		// approve() is asked as "approve:<role>", one name per role, so the
		// name is never a function of the sandbox; what must exist is the
		// function behind it.
		if role, ok := strings.CutPrefix(name, "approve:"); ok && role != "" && r.known[wfApprove] {
			continue
		}
		if role, ok := strings.CutPrefix(name, "review:"); ok && role != "" && r.known[wfReview] {
			continue
		}
		check(name)
	}
	sort.Strings(unknown)
	for n := range r.known {
		known = append(known, n)
	}
	sort.Strings(known)
	return unknown, known
}

// marshalResult is the JSON a result has in the cache and the report. Anything
// with no JSON form is null: the report is a view of the run, not a store the
// run depends on.
func marshalResult(v any) json.RawMessage {
	if e, ok := v.(interface{ Export() any }); ok {
		v = e.Export()
	}
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("null")
	}
	return b
}

func rawArgs(args []any) []json.RawMessage {
	out := make([]json.RawMessage, len(args))
	for i, a := range args {
		out[i] = marshalResult(a)
	}
	return out
}

// clipRaw keeps a JSON value whole when it fits. Past reportClip it becomes a
// JSON string of the beginning, so the field stays valid JSON for every
// consumer and the flag says the value is not the whole.
func clipRaw(raw json.RawMessage) (json.RawMessage, bool) {
	if len(raw) <= reportClip {
		return raw, false
	}
	b, _ := json.Marshal(clipString(string(raw)))
	return b, true
}

func clipString(s string) string {
	if len(s) <= reportClip {
		return s
	}
	return strings.ToValidUTF8(s[:reportClip], "") + "…"
}

func clipArgs(args []json.RawMessage) []json.RawMessage {
	if args == nil {
		return nil
	}
	out := make([]json.RawMessage, len(args))
	for i, a := range args {
		out[i], _ = clipRaw(a)
	}
	return out
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asInt64(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}

func asStrings(v any) []string {
	switch t := v.(type) {
	case []string:
		return append([]string(nil), t...)
	case []any:
		out := make([]string, 0, len(t))
		for _, x := range t {
			out = append(out, fmt.Sprint(x))
		}
		return out
	}
	return []string{}
}

// asSites reads the gate's "sites" payload, which is a [][2]int in process and
// would be a list of pairs of numbers had it been through JSON.
func asSites(v any) [][2]int {
	switch t := v.(type) {
	case [][2]int:
		return append([][2]int(nil), t...)
	case []any:
		var out [][2]int
		for _, x := range t {
			if p, ok := x.([]any); ok && len(p) == 2 {
				out = append(out, [2]int{int(asInt64(p[0])), int(asInt64(p[1]))})
			}
		}
		return out
	}
	return nil
}
