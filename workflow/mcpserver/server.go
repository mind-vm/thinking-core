// Package mcpserver exposes the workflow engine to an MCP client as tools.
//
// It is a thin layer with its own guard. The engine enforces some rules only
// in the HTTP API (the simulator role, the signaler role, admin-only pause and
// kill), so a caller that reaches the engine directly gets none of them. The
// table in guards.go is therefore the whole authorisation story of this
// package, and a test holds it to the set of registered tools.
//
// What is deliberately not here: publishing, confirming or declining criteria,
// closing a case, deciding an approval, answering an input, shadow runs and
// replays, and every write to definitions, principals, webhooks or secrets.
// The assistant proposes, a person decides, over every door (ADR-0035).
package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/diagram"
	"github.com/mind-vm/thinking-core/workflow/flowstate"
)

// Tier names, as --tools lists them.
const (
	TierRead      = "read"
	TierAuthor    = "author"
	TierScenarios = "scenarios"
	TierContents  = "contents"
	TierOps       = "ops"
)

// DefaultTiers is what an MCP server offers when none are asked for: the two
// that cannot read production contents or move an instance.
var DefaultTiers = []string{TierRead, TierAuthor}

// tierRoles are the roles a principal must hold (any one) to be served a tier.
// Checked once at startup so a misconfigured launch fails with the role's
// name instead of offering tools that refuse every call.
var tierRoles = map[string][]string{
	TierRead:      readRoles,
	TierAuthor:    {workflow.AuthorRole},
	TierScenarios: {workflow.AuthorRole},
	TierContents:  {workflow.MCPContentsRole},
	TierOps:       {workflow.MCPOpsRole},
}

// engineAPI is every engine method this package may call. A test compares its
// method set with an allow-list, so a method that publishes, decides or
// replays cannot slip in with a refactor.
type engineAPI interface {
	Authenticate(ctx context.Context, token string) (string, workflow.Actor, error)
	Definitions(ctx context.Context, tenantID string) ([]workflow.DefinitionSummary, error)
	GetDefinition(ctx context.Context, tenantID, id string, version int) (workflow.Definition, error)
	Diagram(ctx context.Context, tenantID, id string, version int) (diagram.Envelope, error)
	DiagramMermaid(ctx context.Context, tenantID, id string, version int) (string, error)
	Blueprint(ctx context.Context, tenantID, id string, version int) (diagram.BlueprintEnvelope, error)
	ListAgents(ctx context.Context, tenantID string, f workflow.AgentFilter) ([]workflow.Agent, error)
	AgentCounts(ctx context.Context, tenantID, definition string) (workflow.AgentCounts, error)
	Get(ctx context.Context, tenantID, agentID string) (workflow.Agent, error)
	FlowState(ctx context.Context, tenantID, id string) (flowstate.State, error)
	Triggers(ctx context.Context, tenantID, definitionID string) ([]workflow.TriggerState, error)
	Simulations(ctx context.Context, tenantID string, limit int) ([]workflow.SimulationRecord, error)
	Simulation(ctx context.Context, tenantID, id string) (workflow.SimulationRecord, error)
	SimulationsCoverage(ctx context.Context, tenantID string, ids []string) (flowstate.State, error)
	// The author tier. AuthorTools is the pinned wrapper that cannot publish
	// or confirm; StartSimulation refuses shadow, replay and exported cases;
	// Review is read-only. Each is here on purpose, none by refactor.
	AuthorTools(tenantID string, actor workflow.Actor) (*workflow.AuthorTools, error)
	StartSimulation(ctx context.Context, tenantID string, actor workflow.Actor, req workflow.SimulationRequest) (workflow.SimulationRecord, error)
	Review(ctx context.Context, tenantID string, actor workflow.Actor, proposalID string) (workflow.Review, error)
	// The contents tier reads what the API shows a principal.
	Steps(ctx context.Context, tenantID, agentID string, after int64, limit int) ([]agentloop.RunStep, error)
	Events(ctx context.Context, tenantID, agentID string, after int64, limit int) ([]workflow.Event, error)
	SignalsPage(ctx context.Context, tenantID, instanceID string, after int64, limit int) ([]workflow.Signal, error)
	ApprovalsPage(ctx context.Context, tenantID, status, after string, limit int) ([]workflow.Approval, error)
	// The ops tier moves instances. There is no Message, Decide or Answer here
	// on purpose: those are a person's words and a person's decisions.
	Start(ctx context.Context, tenantID string, spec workflow.StartSpec) (workflow.Agent, error)
	Signal(ctx context.Context, tenantID string, spec workflow.SignalSpec) (workflow.Signal, error)
	Pause(ctx context.Context, tenantID, agentID string) error
	Resume(ctx context.Context, tenantID, agentID, message string) error
	Kill(ctx context.Context, tenantID, agentID string, hard bool) error
}

// Config is what New needs.
type Config struct {
	Engine *workflow.Engine
	// Token is the principal's bearer token. The tenant's own token is
	// refused: the server acts as a named principal, so the record can say who.
	Token string
	// Tools are the tiers to offer; empty means DefaultTiers.
	Tools []string
	// SessionID names this process's session. The SDK has none over stdio.
	SessionID string
	// Logger receives the internal errors the client is not told about. It
	// must write to stderr, because stdout is the protocol.
	Logger *slog.Logger
}

type server struct {
	eng engineAPI
	// tokenOf and sessionOf say whose token and which session a call belongs
	// to. Over stdio they are constants of the process; over HTTP they read the
	// call's own request, because one server then serves many principals and a
	// field set at startup would be the first caller's for everyone.
	tokenOf   func(*sdk.CallToolRequest) string
	sessionOf func(*sdk.CallToolRequest) string
	tenant    string
	name      string
	log       *slog.Logger
}

// New resolves the token, validates the tiers and returns a server with
// exactly the tools of those tiers registered. It does not run the server.
func New(ctx context.Context, cfg Config) (*sdk.Server, error) {
	if cfg.Engine == nil {
		return nil, errors.New("mcpserver: no engine")
	}
	return newServer(ctx, cfg.Engine, cfg)
}

func newServer(ctx context.Context, eng engineAPI, cfg Config) (*sdk.Server, error) {
	tiers, err := validateTiers(cfg.Tools)
	if err != nil {
		return nil, err
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	tenant, actor, err := eng.Authenticate(ctx, cfg.Token)
	switch {
	case errors.Is(err, workflow.ErrNotFound):
		return nil, errors.New("mcpserver: the token is unknown or revoked")
	case err != nil:
		return nil, fmt.Errorf("mcpserver: resolve token: %w", err)
	case actor.Admin:
		return nil, errors.New("mcpserver: the MCP server acts as a principal, not as the tenant; create one with `workflow principal create`")
	}
	for _, t := range tiers {
		if !holdsAny(actor, tierRoles[t]) {
			return nil, fmt.Errorf("mcpserver: tier %q needs the principal %q to hold %s", t, actor.Name, roleList(tierRoles[t]))
		}
	}
	s := &server{eng: eng, tenant: tenant, name: actor.Name, log: log,
		tokenOf:   func(*sdk.CallToolRequest) string { return cfg.Token },
		sessionOf: func(*sdk.CallToolRequest) string { return cfg.SessionID }}
	srv := s.build(tiers)
	log.Info("mcp server ready", "principal", actor.Name, "tenant", tenant, "tiers", tiers, "session", cfg.SessionID)
	return srv, nil
}

// build registers exactly the tools of the tiers on a new SDK server.
func (s *server) build(tiers []string) *sdk.Server {
	srv := sdk.NewServer(&sdk.Implementation{Name: "workflow", Version: "1"}, nil)
	for _, t := range allTools() {
		if slices.Contains(tiers, t.tier) {
			t.install(s, srv, t)
		}
	}
	return srv
}

// validateTiers refuses what would put the wrong capabilities in one session.
// scenarios is the scenario writer's tier: it sees the criteria and the
// interface but never the code, so it cannot share a session with a tier that
// reads code. That is a launch-time choice, not an engine rule; the engine's
// "the proposer must differ from the scenario author" is the backstop.
func validateTiers(tiers []string) ([]string, error) {
	if len(tiers) == 0 {
		tiers = DefaultTiers
	}
	seen := map[string]bool{}
	var out []string
	for _, t := range tiers {
		t = strings.TrimSpace(t)
		if _, ok := tierRoles[t]; !ok {
			return nil, fmt.Errorf("mcpserver: unknown tool tier %q (have read, author, scenarios, contents, ops)", t)
		}
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	if seen[TierScenarios] && (seen[TierRead] || seen[TierAuthor]) {
		return nil, errors.New("mcpserver: the scenarios tier cannot be combined with read or author: those show the code the scenario writer must not see")
	}
	return out, nil
}

func holdsAny(a workflow.Actor, roles []string) bool {
	return slices.ContainsFunc(roles, func(r string) bool { return slices.Contains(a.Roles, r) })
}

func roleList(roles []string) string {
	if len(roles) == 1 {
		return "the role " + roles[0]
	}
	return "one of the roles " + strings.Join(roles, ", ")
}

// caller is who a tool call acts as, resolved afresh for that call.
type caller struct {
	tenant  string
	actor   workflow.Actor
	session string
}

// resolve looks the token up again, so a revocation or a role change takes
// effect on the next call without restarting the server, and applies the
// tool's guard. Every handler goes through it; none reads s.name or the
// startup roles for a decision.
func (s *server) resolve(ctx context.Context, req *sdk.CallToolRequest, tool string) (caller, error) {
	tenant, actor, err := s.eng.Authenticate(ctx, s.tokenOf(req))
	switch {
	case errors.Is(err, workflow.ErrNotFound):
		return caller{}, clientError("the token is no longer valid; restart the MCP server with a current one")
	case err != nil:
		return caller{}, err
	case actor.Admin || tenant != s.tenant || actor.Name != s.name:
		return caller{}, clientError("the token no longer belongs to the principal this server started with")
	}
	g, ok := toolGuards[tool]
	if !ok {
		// An unregistered guard must not mean "open".
		return caller{}, clientError("no guard is defined for this tool")
	}
	if !g.allows(actor) {
		return caller{}, clientError("the principal " + actor.Name + " needs " + g.describe() + " for " + tool)
	}
	return caller{tenant: tenant, actor: actor, session: s.sessionOf(req)}, nil
}

// clientError is an error whose text the client is meant to read.
type clientErr string

func (e clientErr) Error() string { return string(e) }

func clientError(s string) error { return clientErr(s) }

// fail turns an engine error into what the model reads. The engine's own
// refusals say what to do next, so they pass through; anything else can name a
// table or a query and stays in the log, as in the HTTP API.
func (s *server) fail(tool string, err error) error {
	var ce clientErr
	switch {
	case errors.As(err, &ce):
		return ce
	case errors.Is(err, workflow.ErrNotFound):
		return errors.New("not found")
	case errors.Is(err, workflow.ErrInvalid), errors.Is(err, workflow.ErrState),
		errors.Is(err, workflow.ErrForbidden), errors.Is(err, workflow.ErrQuota),
		errors.Is(err, workflow.ErrInvalidDefinition), errors.Is(err, workflow.ErrUnknownPack):
		return err
	}
	s.log.Error("mcp tool failed", "tool", tool, "principal", s.name, "err", err)
	return errors.New("internal error")
}
