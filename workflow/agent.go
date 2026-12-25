package workflow

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/mind-vm/thinking-core/sandbox"
)

// Status is where an agent stands. The set and the moves between them are
// the state diagram of the fachkonzept, section 5; transition.go holds them.
type Status string

const (
	StatusCreated   Status = "created"
	StatusRunning   Status = "running"
	StatusWaiting   Status = "waiting"
	StatusSleeping  Status = "sleeping"
	StatusPaused    Status = "paused"
	StatusCompleted Status = "completed"
	StatusFailed    Status = "failed"
	StatusKilled    Status = "killed"
)

// Why an agent is waiting or paused, stored in agents.waiting_reason.
const (
	ReasonApproval = "approval"
	ReasonInput    = "input"
	// ReasonAgents is a workflow instance waiting for the agents it started.
	ReasonAgents = "agents"
	// ReasonSignal is a workflow instance waiting for signal(name).
	ReasonSignal = "signal"
	// ReasonConnection is an agent whose call failed with NeedsConnection.
	ReasonConnection    = "connection"
	ReasonMaxIterations = "max_iterations"
	ReasonBudget        = "budget"
	// ReasonPricing is a pause because the definition's pricing cannot be read.
	ReasonPricing = "pricing unreadable"
	// ReasonManual is a pause somebody asked for.
	ReasonManual = "manual"
)

// ErrNotFound is returned for an agent, definition or tenant that does not
// exist, or that belongs to another tenant: the two look the same on purpose.
var ErrNotFound = errors.New("workflow: not found")

// Tenant is the boundary for data, budgets and policy.
type Tenant struct {
	ID        string
	Name      string
	CreatedAt time.Time
}

// Limits bound what one agent of a definition may do. Zero leaves the
// engine's default.
type Limits struct {
	// MaxIterations caps model calls per run (Config.MaxIterations).
	MaxIterations int `json:"max_iterations,omitempty"`
	// MaxCallsPerScript caps gated calls in one script.
	MaxCallsPerScript int `json:"max_calls_per_script,omitempty"`
	// MaxResultBytes caps what one call may return.
	MaxResultBytes int `json:"max_result_bytes,omitempty"`
	// PhaseTimeoutSeconds caps one phase; it can only lower the engine's cap.
	PhaseTimeoutSeconds int `json:"phase_timeout_seconds,omitempty"`
	// BudgetMicros is what an agent of this definition may spend when it
	// was started without a budget of its own. Nil is no limit.
	BudgetMicros *int64 `json:"budget_micros,omitempty"`
	// MaxChildren caps the agents one run of a workflow may start with
	// agent(): a loop that spawns without bound would fill the queue and the
	// budget before anyone looked. It can only lower the engine's default.
	MaxChildren int `json:"max_children,omitempty"`
}

// The kinds of definition. An agent is started with a message and thinks by
// asking a model for scripts; a workflow is started with an input and runs a
// script a person wrote.
const (
	KindAgent    = "agent"
	KindWorkflow = "workflow"
)

// Definition is the template an agent is started from. Versions are numbered
// by the engine and never change once published.
type Definition struct {
	ID      string
	Version int
	// Kind is KindAgent or KindWorkflow; empty is an agent, so a definition
	// written before kinds existed means what it always did.
	Kind        string
	Description string
	// Code is a workflow's script, as its author wrote it. CodeHash is its
	// SHA-256, set by PutDefinition, so what was derived from a version (a
	// diagram, a review) can name the text it came from.
	Code     string
	CodeHash string
	// Language is what Code is written in; empty is JavaScript. Any other must
	// be in Options.Languages of every process that publishes, simulates or
	// runs the workflow.
	Language string
	// Agents are the agent definitions a workflow may call by name, each
	// pinned to the version it meant when the workflow was published.
	Agents map[string]int
	// Model is the model an agent thinks with. A workflow makes no model call
	// itself and may leave it empty.
	Model             string
	SystemPrompt      string
	Packs             []string
	AllowIrreversible []string
	Limits            Limits
	// OutputSchema is the shape the agent's answer must have (the subset in
	// schema.go); empty is none, and then nothing about the agent changes.
	// Only an agent has one: a workflow's output is whatever its code returns.
	OutputSchema json.RawMessage
	// Signals are the names a workflow's code waits for, read from the code at
	// publish. A signal sent under another name is refused.
	Signals []string
	// Triggers say what starts a workflow without a person. Only a workflow
	// has them.
	Triggers Triggers
	// Pricing is read by the budget meter: {"input_micros_per_mtok": n,
	// "output_micros_per_mtok": n}. Empty means a free definition (a local
	// model), whose calls cost nothing; a malformed value is refused by
	// PutDefinition and, if one is stored anyway, pauses the agent.
	Pricing   json.RawMessage
	CreatedAt time.Time

	// WatchCount is how many instances of this version are watched: the
	// watch stays open until that many have completed. PutDefinition takes
	// zero as the default (20). The rest is the engine's: how many have
	// completed, when the watch closed (nil while it is open) and when the
	// version was retired by KillVersion (nil while it can start instances).
	WatchCount     int
	WatchCompleted int
	WatchEndedAt   *time.Time
	RetiredAt      *time.Time
}

// Agent is an addressable identity with an assignment and a status. In the
// core it is a session.
type Agent struct {
	// ErasedAt is when the contents were erased (EraseContent, SetRetention),
	// nil while they are there.
	ErasedAt          *time.Time
	ID                string
	TenantID          string
	DefinitionID      string
	DefinitionVersion int
	// RunVersion is the definition version the current run started with, the
	// number version() returns. DefinitionVersion may move on under a running
	// instance; this does not.
	RunVersion    int
	Status        Status
	Epoch         int64
	Version       int64
	RunID         string
	WaitingReason string
	WakeAt        *time.Time
	// Suspension is what the run is stopped at while the agent waits or sleeps.
	Suspension    *sandbox.Suspension
	PendingResume json.RawMessage
	Failure       string
	// Kind is its definition's kind. Stage and Output are a workflow
	// instance's: the stage it last reached and what it returned.
	Kind   string
	Stage  string
	Output *string
	// CorrelationKey is the business key the instance can be addressed by
	// ("INV-1"), empty when it has none. Unique among the live instances of
	// its definition.
	CorrelationKey string
	// Watched marks an instance started while its version's watch was open.
	// It is fixed at start: closing the watch later does not unwatch it.
	Watched bool
	// ParentID is the instance whose agent() call started this agent, empty
	// for one that was started by a person or a trigger.
	ParentID string
	// ParentSources are the parent's functions that return foreign text, for
	// the taint check of an agent whose task the parent wrote.
	ParentSources []string
	// Origin, OriginRef and StartedBy record how the instance began (see
	// StartSpec). Empty for a row from before they were kept: unknown, not "api".
	Origin           string
	OriginRef        string
	StartedBy        string
	BudgetMicros     *int64
	BudgetUsedMicros int64
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// StartSpec describes the agent to start.
type StartSpec struct {
	// Definition names the definition; Version 0 takes its latest.
	Definition string
	Version    int
	// Message is the first thing the agent is told. A workflow takes Input
	// instead, and Message must be empty.
	Message string
	// Input is any JSON value. A workflow instance reads it as `input`; for
	// an agent it is rendered into the first message (a string as it is,
	// anything else as indented JSON), so Message and Input are exclusive.
	Input json.RawMessage
	// BudgetMicros caps what this agent may spend; nil takes the
	// definition's Limits.BudgetMicros.
	BudgetMicros *int64
	// InitialState is laid over the agent's state when the run starts.
	InitialState json.RawMessage
	// Foreign says a third party wrote Input (a webhook body), not a person.
	// The run's first message is then a constant and the data reaches the
	// script only as state.input, where the taint check can tell it from
	// anything a person said. Input is required and Message is refused.
	Foreign bool
	// Key is the business key of the instance (a workflow's), by which a signal
	// can find it. Empty has none. A live instance of the same definition that
	// has the key already makes the start an ErrState.
	Key string
	// Origin, OriginRef and StartedBy are an audit record of who or what
	// started the instance: api, webhook or mcp (the engine sets cron and
	// child itself). They are never trusted: taint, policy, shadow and replay
	// decide from foreign_input, so a caller cannot launder foreign text by
	// naming an origin. Empty Origin is api, or webhook with Foreign.
	Origin    string
	OriginRef string
	StartedBy string

	// fixedID names the agent a start creates, so that starting the same
	// thing twice (a trigger's slot, replayed) is one agent. Unexported: a
	// caller that chooses ids could take over another's.
	fixedID string
	// originSlot is the cron slot a trigger start is for, recorded in the
	// started event; unexported because only the engine starts from a trigger.
	originSlot string
}
