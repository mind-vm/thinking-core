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
	ReasonApproval      = "approval"
	ReasonInput         = "input"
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
}

// Definition is the template an agent is started from. Versions are numbered
// by the engine and never change once published.
type Definition struct {
	ID                string
	Version           int
	Model             string
	SystemPrompt      string
	Packs             []string
	AllowIrreversible []string
	Limits            Limits
	// Pricing is read by the budget meter: {"input_micros_per_mtok": n,
	// "output_micros_per_mtok": n}. Empty means a free definition (a local
	// model), whose calls cost nothing; a malformed value is refused by
	// PutDefinition and, if one is stored anyway, pauses the agent.
	Pricing   json.RawMessage
	CreatedAt time.Time
}

// Agent is an addressable identity with an assignment and a status. In the
// core it is a session.
type Agent struct {
	ID                string
	TenantID          string
	DefinitionID      string
	DefinitionVersion int
	Status            Status
	Epoch             int64
	Version           int64
	RunID             string
	WaitingReason     string
	WakeAt            *time.Time
	// Suspension is what the run is stopped at while the agent waits or sleeps.
	Suspension       *sandbox.Suspension
	PendingResume    json.RawMessage
	Failure          string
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
	// Message is the first thing the agent is told.
	Message string
	// BudgetMicros caps what this agent may spend; nil takes the
	// definition's Limits.BudgetMicros.
	BudgetMicros *int64
	// InitialState is laid over the agent's state when the run starts.
	InitialState json.RawMessage
}
