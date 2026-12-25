package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sync"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
)

// Effect is a function a script may call whose real work happens after the
// phase that called it has committed, and only if it did.
//
// A script runs before its phase commits, so a handler that sends mail is
// at-least-once: a worker that dies between the send and the commit, or a
// job River hands to a second worker, sends it again. An Effect's handler
// instead records an intent, written in the phase's commit transaction, and a
// River job delivers it afterwards. The script gets a receipt, never the
// outcome.
//
// The gate applies unchanged: Validate, then the policy by Class and Targets,
// then a person if the policy asks, then the staging. An approved effect is
// queued, not yet delivered, so a yes covers the call and not the delivery.
//
// The call's arguments are stored unredacted in the outbox, because Deliver
// needs them as they were: a pack must not take secrets as effect arguments.
// Secrets belong in Deliver's closure, where the model never sees them.
type Effect struct {
	// Class is External or Irreversible. Anything else reaches nobody that
	// needs an outbox, and a Write that can be taken back should be a plain
	// capability.
	Class sandbox.Class

	// Prompt is the TypeScript declare line(s) the model reads. The engine
	// appends that the function returns a receipt, so the model does not
	// wait for or assume an outcome.
	Prompt string

	// Targets says where a call is headed, as FuncSpec.Targets does.
	Targets func(args []any) []string

	// Validate checks the arguments before anyone is asked, as FuncSpec.Validate.
	// An argument that cannot be delivered must fail here, in front of the
	// model, not in the queue where nobody reads the error.
	Validate func(c sandbox.Call) error

	// Unrepeatable says that performing the effect twice does harm and that the
	// receiver does not recognise Delivery.Key: mail over SMTP, a bank transfer
	// without a reference. An attempt whose outcome is not known is then not
	// repeated. The delivery becomes unclear, and a person says what happened
	// (Engine.ResolveEffect).
	Unrepeatable bool

	// MaxAttempts is how often a delivery is tried before it is marked
	// failed. Default 10.
	MaxAttempts int

	// Deliver performs the effect. It may run more than once for one Key
	// (at-least-once: a worker can die after the effect and before it is
	// recorded), so a receiver that cannot dedupe on Key must tolerate that.
	// Return Permanent(err) for an error no retry can fix.
	//
	// For an Unrepeatable effect any other error means that nobody knows
	// whether it happened, unless it is marked with NotPerformed.
	Deliver func(ctx context.Context, d Delivery) error
}

// Delivery is one attempt to perform an Effect.
type Delivery struct {
	// Key is "agent:seq:index", the same for every attempt of one call and
	// different for every call: the idempotency key to hand the receiver.
	Key      string
	TenantID string
	AgentID  string
	// Name is the Effect's name.
	Name string
	// Args are the call's arguments as a JSON array.
	Args json.RawMessage
	// Attempt counts from 1.
	Attempt int
}

type permanentError struct{ err error }

func (p permanentError) Error() string { return p.err.Error() }
func (p permanentError) Unwrap() error { return p.err }

// Permanent marks a delivery error as one a retry cannot fix (a mailbox that
// does not exist): the row is failed at once instead of after MaxAttempts.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanentError{err}
}

type notPerformedError struct{ err error }

func (n notPerformedError) Error() string { return n.err.Error() }
func (n notPerformedError) Unwrap() error { return n.err }

// NotPerformed marks a delivery error after which certainly nothing has
// happened (the connection was refused, the login failed), so that an
// Unrepeatable effect may be tried again. An error in the middle of the
// exchange is not one: a mail server that stops answering after the message was
// sent may well have taken it.
func NotPerformed(err error) error {
	if err == nil {
		return nil
	}
	return notPerformedError{err}
}

const defaultEffectAttempts = 10

// reservedNames are the names an effect may not take: the engine's own
// capabilities, the core's defaults and the sandbox's globals. A clash would
// silently replace one or be replaced by it.
var reservedNames = func() map[string]bool {
	m := map[string]bool{}
	for _, n := range []string{"sleep", "input", "answer", "state", "log", "print", "console", "text", "assert", "parseUrl", "done", "exit",
		// What a workflow script reads as its own globals (wfpack.go).
		"wf", "workflow", "agent", "approve", "review", "stage", "when", "all", "race", "continueAsNew", "ms", "version"} {
		m[n] = true
	}
	for _, c := range agentloop.DefaultCapabilities(nil, "") {
		m[c.Name] = true
	}
	return m
}()

var effectName = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)

// validateEffects refuses at New what would otherwise surface per phase, or
// worse, per delivery.
func validateEffects(effects map[string]Effect, caps map[string]agentloop.Capability) error {
	for name, ef := range effects {
		switch {
		case !effectName.MatchString(name):
			return fmt.Errorf("workflow: effect %q is not a JavaScript identifier", name)
		case ef.Class != sandbox.External && ef.Class != sandbox.Irreversible:
			return fmt.Errorf("workflow: effect %s has class %s; only external and irreversible calls need an outbox", name, ef.Class)
		case ef.Deliver == nil:
			return fmt.Errorf("workflow: effect %s has no Deliver", name)
		case ef.MaxAttempts < 0:
			return fmt.Errorf("workflow: effect %s has a negative MaxAttempts", name)
		}
		if reservedNames[name] {
			return fmt.Errorf("workflow: %s is a name the engine or the sandbox already uses; an effect needs its own", name)
		}
		if _, dup := caps[name]; dup {
			return fmt.Errorf("workflow: %s is both an Effect and a Capability; one name, one function", name)
		}
	}
	return nil
}

// stagedEffect is an intent a handler recorded and the commit has not yet
// written.
type stagedEffect struct {
	Seq   int64
	Index int
	Name  string
	Args  json.RawMessage
}

// effectStage is one phase's staged effects, and what the workflow builtins
// staged beside them (wfpack.go). It lives and dies with the phase: a phase
// that is dropped takes its intents with it, which is the point of staging
// them instead of writing at once.
type effectStage struct {
	mu           sync.Mutex
	items        []stagedEffect
	stages       []stagedStage
	cont         *stagedContinue
	spawns       []stagedSpawn
	correlations []stagedCorrelate
	// branches is what the script's when() calls decided in its current
	// execution (see branchLog).
	branches []branchHit
}

func (s *effectStage) add(it stagedEffect) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.items {
		if x.Seq == it.Seq && x.Index == it.Index {
			return
		}
	}
	s.items = append(s.items, it)
}

func (s *effectStage) staged() []stagedEffect {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]stagedEffect(nil), s.items...)
}

func effectKey(agentID string, seq int64, index int) string {
	return fmt.Sprintf("%s:%d:%d", agentID, seq, index)
}

// effectCapability is the capability a definition enables to give its agent
// one Effect.
func effectCapability(name string, ef Effect, st *effectStage) agentloop.Capability {
	return agentloop.Capability{
		Name:        name,
		Description: name + "(), delivered after this step commits",
		Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{{
				Name:        name,
				Description: name + "(), delivered after this step commits",
				Prompt: ef.Prompt + "\n// " + name + " returns a receipt {id: string, status: \"queued\"} at once. " +
					"The effect happens after this step is saved, not during it, so its outcome is not known to the script.",
				Funcs: []sandbox.FuncSpec{{
					Name:     name,
					Class:    ef.Class,
					Targets:  ef.Targets,
					Validate: ef.Validate,
					Handler: func(c sandbox.Call) (any, error) {
						args, err := effectIntent(name, c)
						if err != nil {
							return nil, err
						}
						st.add(stagedEffect{Seq: c.Session.Seq, Index: c.Index, Name: name, Args: args})
						return effectReceipt(c), nil
					},
					// A simulation hands back the receipt the handler would
					// and stages nothing, so the script sees exactly the
					// shape it will see in production and no intent can
					// reach an outbox. It runs the same identity and
					// serialisation checks, or a simulated effect would pass
					// for arguments the real one refuses.
					Simulate: func(c sandbox.Call, _ *sandbox.SimState) (any, error) {
						if _, err := effectIntent(name, c); err != nil {
							return nil, err
						}
						return effectReceipt(c), nil
					},
				}},
			}}, nil
		},
	}
}

// effectIntent is what an effect call would store: its arguments as JSON. It
// refuses a call with no identity.
func effectIntent(name string, c sandbox.Call) (json.RawMessage, error) {
	// Seq zero is "no identity": without it there is no key, and an intent
	// nobody can recognise twice is the very duplicate this exists to prevent.
	if c.Session.Seq <= 0 {
		return nil, fmt.Errorf("%s: cannot be queued from a step that was not saved; try again", name)
	}
	args, err := json.Marshal(c.Args)
	if err != nil {
		return nil, fmt.Errorf("%s: arguments cannot be sent as JSON: %w", name, err)
	}
	return args, nil
}

// effectReceipt is what the script gets back, in production and in a
// simulation alike.
func effectReceipt(c sandbox.Call) map[string]any {
	return map[string]any{"id": effectKey(c.Session.ID, c.Session.Seq, c.Index), "status": "queued"}
}

// warnBuilder wraps a SandboxBuilder to say once per function when an
// Irreversible one is not an Effect: it is as safe as it was, at-least-once,
// and an operator who wanted more should know which function to move.
type warnBuilder struct {
	agentloop.SandboxBuilder
	e *Engine
}

func (b warnBuilder) Build(ctx context.Context, sess agentloop.Session, scope agentloop.Scope, onEvent sandbox.OnEvent) (*sandbox.Sandbox, func(), error) {
	sb, cleanup, err := b.SandboxBuilder.Build(ctx, sess, scope, onEvent)
	if err != nil {
		return sb, cleanup, err
	}
	for _, sp := range sb.Specs() {
		if sp.Class != sandbox.Irreversible {
			continue
		}
		if _, ok := b.e.opts.Effects[sp.Name]; ok {
			continue
		}
		if _, seen := b.e.warned.LoadOrStore(sp.Name, true); !seen {
			b.e.log.Warn("workflow: an irreversible function is not an Effect, so a crash between its call and the phase's commit runs it twice; register it in Options.Effects to deliver it after the commit",
				"function", sp.Name)
		}
	}
	return sb, cleanup, nil
}

var errNoEffect = errors.New("no Effect with this name is registered in this process")
