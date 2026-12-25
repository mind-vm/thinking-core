package scenario

import (
	"encoding/json"
	"time"
)

// ReportVersion is the shape of Report. Changes are additive only: a consumer
// written against 1 keeps working, and the golden test fails when a field is
// renamed or dropped by accident.
const ReportVersion = 1

// Known call verdicts. The report carries whatever string the gate recorded;
// these are the ones a reader can rely on.
const (
	VerdictAllow = "allow"
)

// Report is the outcome of running one scenario N times.
type Report struct {
	ReportVersion int           `json:"report_version"`
	Scenario      string        `json:"scenario"`
	Definition    DefinitionRef `json:"definition"`
	Summary       Summary       `json:"summary"`
	Runs          []Result      `json:"runs"`
}

// DefinitionRef names what was simulated. Draft is true for an inline
// definition that is not stored anywhere.
type DefinitionRef struct {
	ID      string `json:"id"`
	Version int    `json:"version"`
	Draft   bool   `json:"draft"`
}

// Summary counts runs; Passed means no error and, when the scenario has
// expectations, all of them met.
type Summary struct {
	Runs   int `json:"runs"`
	Passed int `json:"passed"`
	// Probe is the verdict of a model probe; absent for every other report, so
	// theirs are the ones they always were.
	Probe *ProbeSummary `json:"probe,omitempty"`
}

// Probe verdicts. Incomplete says the threshold was not met and at least one
// run ended in error, so the result is about the budget or the provider and
// says nothing about the model: CI must tell the two apart.
const (
	ProbeMet        = "met"
	ProbeMissed     = "missed"
	ProbeIncomplete = "incomplete"
)

// ProbeSummary is what a model probe found.
type ProbeSummary struct {
	Runs     int          `json:"runs"`
	Passed   int          `json:"passed"`
	Required int          `json:"required"`
	Verdict  string       `json:"verdict"`
	Errors   int          `json:"errors"`
	Checks   []ProbeCheck `json:"checks"`
	// Model is the definition's model; the cost is what the meter priced.
	Model        string `json:"model"`
	CostMicros   int64  `json:"cost_micros"`
	InputTokens  int    `json:"input_tokens"`
	OutputTokens int    `json:"output_tokens"`
}

// ProbeCheck says how often one expectation failed over the probe's runs. A
// 17 of 20 that always misses the same check is a different finding from one
// that misses at random.
type ProbeCheck struct {
	Check  string `json:"check"`
	Failed int    `json:"failed"`
}

// NewProbeReport is NewReport plus the probe's verdict. Required counts passes
// only: an errored run is never a pass, or a provider outage would meet a
// threshold.
func NewProbeReport(scenario string, def DefinitionRef, runs []Result, p *Probe, model string) *Report {
	r := NewReport(scenario, def, runs)
	ps := &ProbeSummary{Runs: r.Summary.Runs, Passed: r.Summary.Passed, Required: p.Required(), Model: model, Checks: []ProbeCheck{}}
	idx := map[string]int{}
	for _, run := range r.Runs {
		if run.Status == StatusError {
			ps.Errors++
		}
		ps.CostMicros += run.Model.CostMicros
		ps.InputTokens += run.Model.InputTokens
		ps.OutputTokens += run.Model.OutputTokens
		if run.Expect == nil {
			continue
		}
		for _, c := range run.Expect.Checks {
			i, ok := idx[c.Check]
			if !ok {
				i = len(ps.Checks)
				idx[c.Check] = i
				ps.Checks = append(ps.Checks, ProbeCheck{Check: c.Check})
			}
			if !c.Passed {
				ps.Checks[i].Failed++
			}
		}
	}
	switch {
	case ps.Passed >= ps.Required:
		ps.Verdict = ProbeMet
	case ps.Errors > 0:
		ps.Verdict = ProbeIncomplete
	default:
		ps.Verdict = ProbeMissed
	}
	r.Summary.Probe = ps
	return r
}

// Result is one run. Status is completed, waiting, failed, paused, or error
// for a run the driver itself could not carry out.
type Result struct {
	Run int `json:"run"`
	// Source is the real instance a shadow run replayed; absent for a scenario
	// run, so its report is the one it always was.
	Source *SourceRef `json:"source,omitempty"`
	// Diff is where a shadow run parted from the real instance it replayed;
	// absent for a scenario run, so its report is the one it always was.
	Diff *ShadowDiff `json:"diff,omitempty"`
	// Replay is how a replay's run related to the record it was answered
	// from; absent for every other run, so their reports are unchanged.
	Replay     *ReplayInfo     `json:"replay,omitempty"`
	Status     string          `json:"status"`
	WaitingFor *WaitingForInfo `json:"waiting_for,omitempty"`
	Answer     string          `json:"answer"`
	Failure    string          `json:"failure"`
	// Warnings are what the run finished with that a person should read but
	// that did not change its status (an answer the core accepted although it
	// still broke the output schema). Absent when empty, so a report without
	// any is the one it always was.
	Warnings []string `json:"warnings,omitempty"`
	// Stages and Output are a workflow run's, and absent for an agent's, so
	// the report of an agent scenario is the one it always was.
	Stages []string        `json:"stages,omitempty"`
	Output json.RawMessage `json:"output,omitempty"`
	// Agents are the children the workflow started, in the order it started
	// them; the calls, effects, approvals and gaps of a simulated child are in
	// the lists below, tagged with its name.
	Agents []AgentEntry `json:"agents,omitempty"`
	// Signals are the scenario's signals and what became of each, in the
	// order the scenario listed them. Absent when it sent none.
	Signals []SignalEntry `json:"signals,omitempty"`
	Calls   []CallEntry   `json:"calls"`
	// Branches are the when() calls the workflow's last execution evaluated,
	// one per place and outcome, in the order first seen: the only record of
	// which way a branch went, since when() is not a gated call. Positions
	// are the "(" of the call in the author's code, like a call's. Absent for
	// an agent and for a report made before the log existed.
	Branches   []BranchEntry              `json:"branches,omitempty"`
	Approvals  []ApprovalEntry            `json:"approvals"`
	Inputs     []InputEntry               `json:"inputs"`
	Effects    []EffectEntry              `json:"effects"`
	Gaps       []Gap                      `json:"gaps"`
	Unused     []string                   `json:"unused"`
	Model      ModelUsage                 `json:"model"`
	Duration   Duration                   `json:"duration"`
	World      map[string]json.RawMessage `json:"world"`
	Transcript []TranscriptEntry          `json:"transcript"`
	Expect     *ExpectResult              `json:"expect,omitempty"`
}

// Divergence is the first place new code leaves a recorded run. A migration
// dry run and a replay both report it, so it lives here and not in either.
type Divergence struct {
	// Index is the call's position in the script's calls.
	Index int `json:"index"`
	// Was is what the recorded run had there, Now what the new code does.
	Was string `json:"was"`
	Now string `json:"now"`
	// Line and Col are the call's position in the new code as its author
	// wrote it; zero when the new code never reached a call there.
	Line int `json:"line,omitempty"`
	Col  int `json:"col,omitempty"`
}

// ReplayInfo says how far a replay followed the record of the instance it
// replayed.
type ReplayInfo struct {
	// Recorded is how many calls the record holds, Answered how many of them
	// answered a call of the new code.
	Recorded int `json:"recorded"`
	Answered int `json:"answered"`
	// Divergence is the first call where the new code left the record; nil
	// when it followed it to the end.
	Divergence *Divergence `json:"divergence,omitempty"`
	Reason     string      `json:"reason,omitempty"`
	// Unrecorded names calls the record cannot hold (a sensitive read leaves
	// no row), answered by the scenario or the pack instead. Limited lists
	// what the comparison could not check.
	Unrecorded []string `json:"unrecorded,omitempty"`
	Limited    []string `json:"limited,omitempty"`
}

// SourceRef names the real instance a shadow run replayed.
type SourceRef struct {
	InstanceID string    `json:"instance_id"`
	Version    int       `json:"version"`
	CreatedAt  time.Time `json:"created_at"`
}

// WaitingForInfo says what a waiting run is blocked on: Kind is approval, ask,
// sleep or signal; Call is the function that asked.
type WaitingForInfo struct {
	Kind     string   `json:"kind"`
	Call     string   `json:"call,omitempty"`
	Question string   `json:"question,omitempty"`
	Reason   string   `json:"reason,omitempty"`
	Roles    []string `json:"roles,omitempty"`
	// Agent is the child the run waits in; empty when the workflow itself
	// waits.
	Agent string `json:"agent,omitempty"`
}

// SignalEntry is one signal of the scenario. Times are milliseconds after the
// run's start. A signal no signal() took is Consumed false and has no call.
type SignalEntry struct {
	Name         string `json:"name"`
	AtMs         int64  `json:"at_ms"`
	Consumed     bool   `json:"consumed"`
	ConsumedAtMs *int64 `json:"consumed_at_ms,omitempty"`
	// Seq and Index identify the call that took it, as a CallEntry's do.
	Seq   *int `json:"seq,omitempty"`
	Index *int `json:"index,omitempty"`
}

// Agent statuses and sources of an AgentEntry.
const (
	AgentStub      = "stub"
	AgentSimulated = "simulated"
	AgentMissing   = "missing"
)

// AgentEntry is one agent() a workflow made. Source says what answered it:
// the scenario's stub, a run of the agent itself, or nobody (a gap). Status is
// completed, failed or waiting.
type AgentEntry struct {
	Name    string `json:"name"`
	Source  string `json:"source"`
	Status  string `json:"status"`
	Answer  string `json:"answer,omitempty"`
	Failure string `json:"failure,omitempty"`
}

// CallEntry is one gated call, identified by (Seq, Index) like the call
// cache. Args and Result are absent for a sensitive call, and Result is
// clipped (ResultTruncated).
type CallEntry struct {
	Seq     int               `json:"seq"`
	Index   int               `json:"index"`
	Name    string            `json:"name"`
	Class   string            `json:"class"`
	Args    []json.RawMessage `json:"args,omitempty"`
	Targets []string          `json:"targets"`
	Verdict string            `json:"verdict"`
	// Source says what answered the call: scenario, pack, real (a shadow
	// run's read of a real system), recorded (a replay's answer from the
	// source instance's record) or missing (a gap).
	Source          string          `json:"source"`
	Result          json.RawMessage `json:"result,omitempty"`
	Error           string          `json:"error"`
	ResultTruncated bool            `json:"result_truncated"`
	// Line and Col say where in the script the call was made, and Sites the
	// chain of open calls that led there (innermost first, Line and Col are
	// Sites[0]), as [line, col] pairs from 1. A workflow's are in the author's
	// code, columns count UTF-8 bytes. Absent when the run's script is not
	// positioned (a call from a host function, say), so a report without them
	// is the one it always was.
	Line  int      `json:"line,omitempty"`
	Col   int      `json:"col,omitempty"`
	Sites [][2]int `json:"sites,omitempty"`
	// Agent is the child that made the call; empty for the run's own.
	Agent string `json:"agent,omitempty"`
	// Sensitive marks a call whose arguments and result the report withholds;
	// a shadow diff needs it to mirror what the call cache records.
	Sensitive bool `json:"sensitive,omitempty"`
}

// BranchEntry is one outcome a when() reached: where, under what label, and
// whether its condition was truthy.
type BranchEntry struct {
	Line  int    `json:"line"`
	Col   int    `json:"col"`
	Label string `json:"label"`
	Value bool   `json:"value"`
}

// ApprovalEntry is one approval that was asked, with the answer the scenario
// gave ("" when it had none, which is why the run waits).
type ApprovalEntry struct {
	Call     string   `json:"call"`
	Seq      int      `json:"seq"`
	Index    int      `json:"index"`
	Question string   `json:"question"`
	Reason   string   `json:"reason"`
	Roles    []string `json:"roles"`
	Answer   string   `json:"answer"`
	Edited   []string `json:"edited,omitempty"`
	Agent    string   `json:"agent,omitempty"`
}

// InputEntry is one ask() and the answer it got.
type InputEntry struct {
	Question string          `json:"question"`
	Answer   json.RawMessage `json:"answer"`
	Agent    string          `json:"agent,omitempty"`
}

// EffectEntry is something that would have left the system: an executed Write
// or Irreversible call, or an engine effect (Outbox).
type EffectEntry struct {
	Name    string            `json:"name"`
	Class   string            `json:"class"`
	Args    []json.RawMessage `json:"args"`
	Targets []string          `json:"targets"`
	Outbox  bool              `json:"outbox"`
	Agent   string            `json:"agent,omitempty"`
}

// Gap is a call nobody could answer. Why names the way out, in the author's
// terms (what to put under functions:).
type Gap struct {
	Name  string `json:"name"`
	Seq   int    `json:"seq"`
	Index int    `json:"index"`
	Why   string `json:"why"`
	Agent string `json:"agent,omitempty"`
}

// ModelUsage is what the model cost; all zero for a scripted run.
type ModelUsage struct {
	Calls        int   `json:"calls"`
	InputTokens  int   `json:"input_tokens"`
	OutputTokens int   `json:"output_tokens"`
	CostMicros   int64 `json:"cost_micros"`
}

// Duration separates the virtual time the run spanned from the real time it
// took.
type Duration struct {
	SimulatedMs int64 `json:"simulated_ms"`
	WallMs      int64 `json:"wall_ms"`
}

// TranscriptEntry is one step of the run's log, in order.
type TranscriptEntry struct {
	Seq     int    `json:"seq"`
	Type    string `json:"type"`
	Content string `json:"content"`
}

// ExpectResult is the verdict of Evaluate.
type ExpectResult struct {
	Passed bool    `json:"passed"`
	Checks []Check `json:"checks"`
}

// Check is one expectation and what was found.
type Check struct {
	Check  string `json:"check"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail"`
}

// NewReport assembles a Report and makes it serialisable the way consumers
// read it: every list is a list, never null, so a consumer indexing `.length`
// or ranging over one does not have to guard.
func NewReport(scenario string, def DefinitionRef, runs []Result) *Report {
	r := &Report{ReportVersion: ReportVersion, Scenario: scenario, Definition: def}
	r.Runs = make([]Result, len(runs))
	for i, run := range runs {
		run.normalize()
		r.Runs[i] = run
		if run.Passed() {
			r.Summary.Passed++
		}
	}
	r.Summary.Runs = len(runs)
	return r
}

// Passed reports whether the run counts as a success: it ended in a status the
// driver could produce and every expectation, if any, held.
func (r *Result) Passed() bool {
	if r.Status == StatusError {
		return false
	}
	return r.Expect == nil || r.Expect.Passed
}

func (r *Result) normalize() {
	if r.Calls == nil {
		r.Calls = []CallEntry{}
	}
	for i := range r.Calls {
		if r.Calls[i].Targets == nil {
			r.Calls[i].Targets = []string{}
		}
	}
	if r.Approvals == nil {
		r.Approvals = []ApprovalEntry{}
	}
	for i := range r.Approvals {
		if r.Approvals[i].Roles == nil {
			r.Approvals[i].Roles = []string{}
		}
	}
	if r.Inputs == nil {
		r.Inputs = []InputEntry{}
	}
	if r.Effects == nil {
		r.Effects = []EffectEntry{}
	}
	for i := range r.Effects {
		if r.Effects[i].Targets == nil {
			r.Effects[i].Targets = []string{}
		}
		if r.Effects[i].Args == nil {
			r.Effects[i].Args = []json.RawMessage{}
		}
	}
	if r.Gaps == nil {
		r.Gaps = []Gap{}
	}
	if r.Unused == nil {
		r.Unused = []string{}
	}
	if r.World == nil {
		r.World = map[string]json.RawMessage{}
	}
	if r.Transcript == nil {
		r.Transcript = []TranscriptEntry{}
	}
	if r.Expect != nil && r.Expect.Checks == nil {
		r.Expect.Checks = []Check{}
	}
}
