// Package scenario is the file format an assistant or a CI job uses to say
// "run this agent against this world and check what it did", and the report
// that comes back. It is pure: no database, no sandbox, no clock. Running a
// scenario lives elsewhere, so the format can be parsed, validated and its
// expectations evaluated by anything that holds a Report, including a
// pre-commit hook.
//
// Semantics the driver must follow when it runs a scenario, and that Evaluate
// already applies:
//   - Evaluate works on one run (Result), not the whole Report; a nil Expect
//     still runs the automatic gaps check.
//   - expect.approvals is the exact set of calls approval was asked for;
//     expect.effects is containment (extras allowed, [] means none);
//     expect.calls and expect.never count every call whatever its verdict.
//   - Whether functions: and answers: keys name real functions is not checked
//     here: only the driver knows the sandbox, so it fails a "scenario" check
//     for typos.
//   - world: values are any JSON, seeding the simulated state.
package scenario

import (
	"encoding/json"
	"fmt"
	"time"
)

// DefaultStart and DefaultSeed are what a scenario without `start` or `seed`
// runs with. They are fixed values, never time.Now: the same file must give
// the same report tomorrow.
var DefaultStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

const DefaultSeed int64 = 1

// Model kinds. Real is parsed so the error can say when it arrives.
const (
	ModelScripted = "scripted"
	ModelReal     = "real"
)

// MaxProbeRuns caps probe.runs so one file cannot be an open-ended bill: a
// probe spends real money on every run.
const MaxProbeRuns = 50

// Run statuses an expectation may name. The report adds StatusError for a run
// the driver itself could not carry out; a scenario cannot ask for it.
const (
	StatusCompleted = "completed"
	StatusWaiting   = "waiting"
	StatusFailed    = "failed"
	StatusPaused    = "paused"
	StatusError     = "error"
	// StatusKilled is how an agent ends that a race or a deadline cut off.
	StatusKilled = "killed"
)

// Approval decisions a scenario can give.
const (
	DecisionApprove = "approve"
	DecisionDeny    = "deny"
	DecisionExpire  = "expire"
	// DecisionWithdraw: the question is taken back before anybody answers.
	DecisionWithdraw = "withdraw"
)

// OriginWebhook is a start by a third party: its input is foreign text.
const OriginWebhook = "webhook"

// Scenario is one file. The json tags are the only schema: the CLI reads the
// file and the API takes the same document as a request body.
type Scenario struct {
	Name string `json:"name"`
	// Agent and Workflow are a definition id, or id@version; Definition is an
	// inline draft instead (kind "workflow" makes it a workflow scenario).
	// Exactly one of the three is set.
	Agent      string          `json:"agent,omitempty"`
	Workflow   string          `json:"workflow,omitempty"`
	Definition json.RawMessage `json:"definition,omitempty"`
	// Input is raw because a workflow takes any JSON and an agent a string:
	// which one is allowed depends on what the scenario runs, so Validate
	// decides and InputText reads. omitempty drops only an absent input; a
	// workflow's `null` is a value and survives a stored scenario.
	Input json.RawMessage `json:"input,omitempty"`
	// Origin says who started the run: empty is a person (the control API),
	// OriginWebhook a third party whose input the taint check must not trust.
	Origin    string         `json:"origin,omitempty"`
	Followups []string       `json:"followups,omitempty"`
	State     map[string]any `json:"state,omitempty"`
	// Start and Seed are pointers so "absent" is distinguishable from a
	// deliberate zero; use StartTime and SeedValue.
	Start     *time.Time                 `json:"start,omitempty"`
	Seed      *int64                     `json:"seed,omitempty"`
	Model     string                     `json:"model,omitempty"`
	LLM       []LLMReply                 `json:"llm,omitempty"`
	World     map[string]json.RawMessage `json:"world,omitempty"`
	Functions map[string]FuncAnswer      `json:"functions,omitempty"`
	Answers   Answers                    `json:"answers,omitempty"`
	// Agents answers the children a workflow starts with agent(), by the
	// agent's name in the workflow's own list.
	Agents map[string]AgentAnswer `json:"agents,omitempty"`
	// Signals are the signals the outside world sends the workflow, in the
	// order they were listed: that order is the tie-break between two that
	// arrive at the same instant, as the engine's by-id order is.
	Signals []SignalAnswer `json:"signals,omitempty"`
	// Shadow makes the scenario a shadow run: the engine reads real systems
	// for the functions that declare it safe, and the input, origin and start
	// come from real instances the request names, not from this file. Which
	// sources to replay is the request's, so none of it lives here.
	Shadow *Shadow `json:"shadow,omitempty"`
	// Replay makes the scenario a replay of ended workflow instances: the
	// engine answers the new code from what each instance recorded, and takes
	// the input, origin, signals, approvals and children from the instance too.
	// Which instances is the request's, so none of it lives here.
	Replay *Replay `json:"replay,omitempty"`
	// Case says the file was exported from production (a replay's case): its
	// answers are recorded production data. The engine's StartSimulation
	// refuses such a scenario for a caller who may not read production, so a
	// simulator-only token cannot turn a case file into a report it reads.
	Case *CaseOrigin `json:"case,omitempty"`
	// Probe makes the scenario a model probe: it runs Runs times on the real
	// model and the file says how many must pass. The threshold lives here and
	// not in a flag so CI decides by what was reviewed.
	Probe  *Probe  `json:"probe,omitempty"`
	Expect *Expect `json:"expect,omitempty"`
	// Criteria are the acceptance criteria (K1, K2, ...) of an authoring case
	// this scenario is evidence for. The runner ignores them: only the
	// proposal check reads them, to see that every criterion has a passing
	// scenario.
	Criteria []string `json:"criteria,omitempty"`
}

// Probe is the threshold of a model probe. Pass is a pointer so that an
// absent value (all runs must pass) differs from a deliberate zero.
type Probe struct {
	Runs int  `json:"runs"`
	Pass *int `json:"pass,omitempty"`
	// MaxCostMicros caps the whole probe, over every run and child; zero is
	// no cap of its own (the caller's cap and each definition's still hold).
	MaxCostMicros int64 `json:"max_cost_micros,omitempty"`
}

// Required is how many runs must pass for the probe to be met.
func (p *Probe) Required() int {
	if p.Pass == nil {
		return p.Runs
	}
	return *p.Pass
}

// IsProbe reports whether the scenario asks the real model N times.
func (s *Scenario) IsProbe() bool { return s.Probe != nil }

// CaseOrigin marks a scenario written from a replay's record. It is an
// accident guard, not a boundary: a person can delete the block.
type CaseOrigin struct {
	Instance string `json:"instance"`
	Replay   string `json:"replay,omitempty"`
	// ExportedAt is RFC 3339 text, not a time.Time, so the file round-trips
	// byte for byte whatever the zone or precision.
	ExportedAt string `json:"exported_at"`
}

// Replay is the scenario's part of a replay. It has no fields: everything a
// replay needs comes from the source instance, and a field here would be a
// second place to say it.
type Replay struct{}

// Shadow is the scenario's part of a shadow run.
type Shadow struct {
	// Hosts are the hosts an External call may really reach (fetch). They are
	// listed in the file so the author sees what the run may touch; the engine
	// also requires each to be one the tenant allows.
	Hosts []string `json:"hosts,omitempty"`
}

// IsWorkflow says whether the scenario runs a workflow: it names one, or its
// inline definition says kind "workflow". Only the kind key is read here; the
// driver parses the definition properly.
func (s *Scenario) IsWorkflow() bool {
	if s.Workflow != "" {
		return true
	}
	if len(s.Definition) == 0 {
		return false
	}
	var k struct {
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal(s.Definition, &k)
	return k.Kind == "workflow"
}

// InputText is an agent's input: the string it is. A workflow's input is
// read from Input as the JSON it is; for anything else this is "".
func (s *Scenario) InputText() string {
	var t string
	if json.Unmarshal(s.Input, &t) != nil {
		return ""
	}
	return t
}

// StartTime is the virtual clock's start.
func (s *Scenario) StartTime() time.Time {
	if s.Start == nil {
		return DefaultStart
	}
	return s.Start.UTC()
}

// SeedValue is the Math.random seed.
func (s *Scenario) SeedValue() int64 {
	if s.Seed == nil {
		return DefaultSeed
	}
	return *s.Seed
}

// ModelKind is Model with its default applied. A shadow run of an agent asks
// the real model: replaying real inputs through a script would test the script.
func (s *Scenario) ModelKind() string {
	if s.Model == "" {
		if s.Shadow != nil && !s.IsWorkflow() {
			return ModelReal
		}
		return ModelScripted
	}
	return s.Model
}

// LLMReply is one scripted model turn: JavaScript the agent "wrote", or plain
// prose. Exactly one is set.
type LLMReply struct {
	Script string `json:"script,omitempty"`
	Text   string `json:"text,omitempty"`
}

// Answer is what a function returns: a value or an error, never both.
// Returns is raw so `returns: null` is distinguishable from no answer.
type Answer struct {
	Returns json.RawMessage `json:"returns,omitempty"`
	Error   *string         `json:"error,omitempty"`
	// Never marks a child that did not end before the wait did (a race loser
	// the engine killed, a branch the timeout killed). It is set only by the
	// engine's replay, never read from a file (json:"-"), and Error then holds
	// why it was killed.
	Never bool `json:"-"`
	// Pending marks a child still unanswered when the instance's own wait was
	// cut off (the parent was killed while waiting): the replay leaves the wait
	// suspended there. Replay-only, like Never.
	Pending bool `json:"-"`
	// Killed is a child that ended killed before the wait was decided (an
	// operator's kill): it answers at once, as a killed child, with Error as why.
	Killed bool `json:"-"`
}

func (a Answer) set() int {
	n := 0
	if a.Returns != nil {
		n++
	}
	if a.Error != nil {
		n++
	}
	return n
}

// WhenAnswer answers only calls whose arguments contain Args as a JSON
// subset.
type WhenAnswer struct {
	Args []json.RawMessage `json:"args"`
	Answer
}

// FuncAnswer is the scenario's answer for one function, keyed by policy name.
// Exactly one of the four forms is used (checked by Validate).
type FuncAnswer struct {
	Answer
	Sequence []Answer     `json:"sequence,omitempty"`
	When     []WhenAnswer `json:"when,omitempty"`
}

// AgentAnswer is what stands in for one agent a workflow calls. Returns or
// Error stubs it (every call of it gets that answer, and nothing runs); LLM
// runs the agent for real, with its pinned definition, its tools and policy,
// and these replies in place of the model. The replies are one queue for the
// agent's name, spent in order across all of its runs in the scenario, as a
// model endpoint scripted by name would spend them. Sequence answers the
// agent's calls one entry each, in the order the workflow started them, so a
// workflow that calls one agent twice can be given two different outputs; a
// call past its end is a gap, not a repeat of the last.
type AgentAnswer struct {
	Answer
	LLM      []LLMReply `json:"llm,omitempty"`
	Sequence []Answer   `json:"sequence,omitempty"`
}

// SignalAnswer is one signal sent to the workflow. At is how long after the
// run's start it arrives ("36h", "300ms"); absent says it was there before the
// run began, as a signal sent right after the instance started is. A signal
// is taken by the first signal() of its name that has not yet been given one,
// oldest arrival first.
type SignalAnswer struct {
	Name string `json:"name"`
	// Payload is a JSON object; absent is {}.
	Payload json.RawMessage `json:"payload,omitempty"`
	At      string          `json:"at,omitempty"`
}

// ApprovalAnswer is one answer to an approval request.
type ApprovalAnswer struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
	// Role is the role the answering person claims; it must be one the
	// policy names for the call, otherwise the approval stays unanswered.
	Role string `json:"role,omitempty"`
	// Edits are the fields the person changes, by name; only with approve, and
	// only for a review(), asked as "review:<role>".
	Edits map[string]json.RawMessage `json:"edits,omitempty"`
}

// ApprovalAnswers is the answers for one function: a single answer applies to
// every occurrence, a list is consumed one per occurrence. In the file each
// answer is `approve`, `deny`, `expire`, `withdraw` or {decision, reason, role, edits}.
type ApprovalAnswers struct {
	Each []ApprovalAnswer
	// Repeat is true for the scalar/object form, which answers every
	// occurrence the same way.
	Repeat bool
}

// AskAnswer answers a question the script put through ask(). An empty Match
// answers whatever comes next.
type AskAnswer struct {
	Match  string
	Answer json.RawMessage
}

// Answers is everything a person would have said during the run.
type Answers struct {
	Approvals map[string]ApprovalAnswers `json:"approvals,omitempty"`
	Ask       []AskAnswer                `json:"ask,omitempty"`
}

// Expect is what the run must have done. Absent fields are not checked,
// except that gaps fail the run unless AllowGaps is set.
type Expect struct {
	Status     string      `json:"status,omitempty"`
	WaitingFor *WaitingFor `json:"waiting_for,omitempty"`
	// Approvals is the exact set of calls approval was asked for. A non-nil
	// empty list means "none were asked".
	Approvals []ApprovalExpect `json:"approvals,omitempty"`
	// Effects must each be found among the executed effects. A non-nil empty
	// list means "no effect happened".
	Effects []EffectExpect `json:"effects,omitempty"`
	Calls   []CallExpect   `json:"calls,omitempty"`
	Never   []string       `json:"never,omitempty"`
	Answer  *AnswerExpect  `json:"answer,omitempty"`
	// Stages is the exact ordered list of stage() names a workflow reached;
	// a non-nil empty list means none. It has no omitempty so that "none"
	// survives the stored scenario, which would otherwise read as unchecked.
	Stages []string `json:"stages"`
	// Agents checks how many agents a workflow started and how they ended.
	Agents []AgentExpect `json:"agents,omitempty"`
	// Output is a JSON subset of what a workflow returned.
	Output    json.RawMessage `json:"output,omitempty"`
	AllowGaps bool            `json:"allow_gaps,omitempty"`
}

// WaitingFor names what a waiting run is blocked on.
type WaitingFor struct {
	Kind string `json:"kind"`
	Call string `json:"call,omitempty"`
	// Agent is the child the run waits in, when it is a child that waits.
	Agent string `json:"agent,omitempty"`
}

// AgentExpect matches the agents a workflow started: those named Name (and, if
// Status is set, ended in it). A nil Count means "at least one"; 0 means none.
type AgentExpect struct {
	Name   string `json:"name"`
	Count  *int   `json:"count,omitempty"`
	Status string `json:"status,omitempty"`
}

// ApprovalExpect is `createInvoice` or {call, roles, reason_contains}.
type ApprovalExpect struct {
	Call           string   `json:"call"`
	Roles          []string `json:"roles,omitempty"`
	ReasonContains string   `json:"reason_contains,omitempty"`
}

// EffectExpect is {name: {…}} (the arguments are a subset of the first
// argument) or the long form {call, args, target, contains, count}. Short is set for
// the first form.
type EffectExpect struct {
	CallExpect
	Short bool
}

// CallExpect matches calls by name, argument subset, target and count. A nil
// Count means "at least once".
type CallExpect struct {
	Call   string            `json:"call"`
	Args   []json.RawMessage `json:"args,omitempty"`
	Target string            `json:"target,omitempty"`
	// Contains is a text that must stand somewhere in the arguments, for a
	// scenario that knows what a mail says and not how it is sent.
	Contains string `json:"contains,omitempty"`
	Count    *int   `json:"count,omitempty"`
}

// AnswerExpect checks the run's answer; exactly one matcher is set.
type AnswerExpect struct {
	Equals   *string         `json:"equals,omitempty"`
	Contains *string         `json:"contains,omitempty"`
	Matches  *string         `json:"matches,omitempty"`
	JSON     json.RawMessage `json:"json,omitempty"`
}

// Error is a problem in a scenario, at a field path such as
// "functions.createInvoice.sequence[1]".
type Error struct {
	Path string
	Msg  string
}

func (e *Error) Error() string {
	if e.Path == "" {
		return e.Msg
	}
	return fmt.Sprintf("%s: %s", e.Path, e.Msg)
}
