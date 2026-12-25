package agentloop

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
)

// DefaultCapabilities is the general-purpose bundle most agents want:
// require() (always on), require('http'), require('markdown'), fetch() /
// htmlToMarkdown(), and — when llmClient is non-nil — ai() / aiJSON().
// model is the model passed to every ai()/aiJSON() sub-call; empty uses
// the client's own default.
//
// Passing llmClient == nil is valid: the "ai" capability's Build then
// returns (nil, nil) and the session simply has no ai()/aiJSON()
// primitive, rather than failing to start.
func DefaultCapabilities(llmClient llm.Client, model string) []Capability {
	return []Capability{
		{
			Name:        "require",
			Description: "CommonJS-style require() resolver",
			AlwaysOn:    true,
			Build: func(bc BuildContext) ([]sandbox.Pack, error) {
				return []sandbox.Pack{sandbox.RequirePack()}, nil
			},
		},
		{
			Name:        "markdown",
			Description: "require('markdown') helpers",
			Build: func(BuildContext) ([]sandbox.Pack, error) {
				return []sandbox.Pack{sandbox.MarkdownModulePack()}, nil
			},
		},
		{
			Name:        "http",
			Description: "require('http') verbs",
			Build: func(BuildContext) ([]sandbox.Pack, error) {
				return []sandbox.Pack{sandbox.HttpModulePack()}, nil
			},
		},
		{
			Name:        "fetch",
			Description: "fetch() + htmlToMarkdown()",
			Build: func(bc BuildContext) ([]sandbox.Pack, error) {
				return []sandbox.Pack{sandbox.FetchPack(bc.Ctx)}, nil
			},
		},
		{
			Name:        "ai",
			Description: "ai() / aiJSON() against the configured LLM",
			Build: func(bc BuildContext) ([]sandbox.Pack, error) {
				if llmClient == nil {
					return nil, nil
				}
				return []sandbox.Pack{sandbox.AIPack(bc.Ctx, llmClient, model)}, nil
			},
		},
	}
}

// DefaultSandboxBuilder is the simplest SandboxBuilder: it composes a
// fixed Capabilities list into a fresh sandbox.Sandbox for every Run,
// filtered by EnabledCapabilities (nil = all enabled). Applications whose
// capability set varies per scope/session (e.g. a per-tenant allowlist
// pulled from a database) should implement SandboxBuilder themselves —
// its Build method is a good starting point to copy.
type DefaultSandboxBuilder struct {
	// Capabilities is the full set this builder can install; each
	// Build call filters it down via EnabledCapabilities.
	Capabilities []Capability

	// EnabledCapabilities is the allowlist passed through to every
	// capability's BuildContext. nil means "all enabled".
	EnabledCapabilities *[]string

	// MaxLogBytes caps one turn's log() output. Zero uses
	// sandbox.DefaultMaxLogBytes; negative removes the cap.
	//
	// Worth lowering for a small context window: a turn's logs are
	// replayed in every later prompt of the session, so this is a
	// per-turn cost that compounds. Profile.MaxLogBytes derives a value
	// from a model's window.
	MaxLogBytes int

	// MemoryLimit is what the values of one run's scripts may take, in bytes.
	// Zero uses sandbox.DefaultMemoryLimit; negative removes the limit. A host
	// with many runs at once lowers it: see sandbox.Sandbox.SetMemoryLimit.
	MemoryLimit int64

	// CorePrompt replaces the sandbox's core declarations (answer, log,
	// console, …) in the system prompt; the globals stay registered.
	// Empty keeps the default.
	CorePrompt string

	// NoDiscovery leaves out skillList/skillGet and help, for an agent
	// with nothing to discover. Optional; false installs them.
	NoDiscovery bool

	// Gate supplies who can be asked to approve a call, where approvals are
	// remembered, and any caps (see sandbox.GateConfig). Optional; nil wires
	// nothing, so a call the policy answers with Approve is refused with its
	// reason and approvals are remembered for the sandbox's life only.
	//
	// It is a function of the BuildContext because the answer is usually
	// per run: the requester that reaches this run's user, and the session
	// the grants belong to.
	Gate func(BuildContext) (sandbox.GateConfig, error)
}

// Build implements SandboxBuilder. A capability whose Build fails is
// logged and skipped — via a "warning" sandbox.Event when onEvent is
// non-nil, and always via slog — rather than aborting the whole
// session: one flaky capability shouldn't deny the user their turn.
func (b *DefaultSandboxBuilder) Build(ctx context.Context, sess Session, scope Scope, onEvent sandbox.OnEvent) (*sandbox.Sandbox, func(), error) {
	bc := BuildContext{
		Ctx:                 ctx,
		Scope:               scope,
		SessionID:           sess.ID,
		MessageID:           sess.MessageID,
		EnabledCapabilities: b.EnabledCapabilities,
	}

	var packs []sandbox.Pack
	for _, cap := range b.Capabilities {
		if !cap.AlwaysOn && !capabilityAllowed(cap.Name, b.EnabledCapabilities) {
			continue
		}
		built, err := cap.Build(bc)
		if err != nil {
			slog.WarnContext(ctx, "agentloop: capability build failed", "name", cap.Name, "error", err)
			if onEvent != nil {
				onEvent(sandbox.Event{Kind: sandbox.EventWarning, Summary: "capability unavailable this run: " + cap.Name, Detail: err.Error()})
			}
			continue
		}
		packs = append(packs, built...)
	}

	// skillList()/skillGet() introspect the union of every other pack;
	// help() reads every pack's HelpEntries, so both go last.
	if !b.NoDiscovery {
		skills := make([]sandbox.SkillInfo, 0, len(packs))
		for _, p := range packs {
			kind := p.SkillType
			if kind == "" {
				kind = "pack"
			}
			skills = append(skills, sandbox.SkillInfo{Name: p.Name, Description: p.Description, Type: kind})
		}
		packs = append(packs, sandbox.SkillDiscoveryPack(skills), sandbox.HelpPack())
	}

	sb := sandbox.New(packs...)
	// Grants are scoped by session, so an approval given in one session
	// never covers another.
	sb.SetSession(sandbox.Session{ID: sess.ID})
	if b.Gate != nil {
		gate, err := b.Gate(bc)
		if err != nil {
			return nil, nil, fmt.Errorf("gate: %w", err)
		}
		sb.SetGate(gate)
	}
	sb.SetCorePrompt(b.CorePrompt)
	sb.SetOnEvent(onEvent)
	sb.SetMaxLogBytes(b.MaxLogBytes)
	if b.MemoryLimit != 0 {
		sb.SetMemoryLimit(b.MemoryLimit)
	}
	return sb, func() {}, nil
}

func capabilityAllowed(name string, enabled *[]string) bool {
	if enabled == nil {
		return true
	}
	for _, n := range *enabled {
		if n == name {
			return true
		}
	}
	return false
}

var _ SandboxBuilder = (*DefaultSandboxBuilder)(nil)
