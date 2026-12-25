package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/mind-vm/goja"
)

// The gate is the one place a script's call crosses into the host. Every Go
// function a pack binds goes through Sandbox.Func, and Func wraps it so that
// counting, argument checks, the policy, the approval and the event happen in
// one order for all of them. Before it, each pack carried its own copy of
// "ask the policy, then ask the user, then remember the answer"; the copies
// drifted (one remembered by hostname, one by question text, one not at all),
// and a new pack that forgot the check was silent about it.
//
// The core globals — log, print, console, text, assert, answer, parseUrl,
// done/exit, state — are deliberately not gated. They never reach the host:
// they read and write the runtime's own memory, and gating them would make
// every script pay for calls that cannot do anything.

// Class says what a function can do to the world, which is what a policy
// decides on. A policy written against the class keeps working when a pack
// adds a function.
type Class uint8

const (
	// Read observes something the user pointed the agent at: a workspace
	// file, a stored document, a page already open. Not worth a prompt each.
	Read Class = iota + 1
	// Compute runs inside the sandbox or spends only the run's own budget:
	// parsing, rendering a block, a model sub-call.
	Compute
	// Write changes something that outlives the run, and can be changed back.
	Write
	// External reaches off the host: a URL, a browser page, an address.
	External
	// Irreversible does something that cannot be taken back: a command, a
	// mail, a tool of a server whose effects are unknown.
	Irreversible
)

func (c Class) String() string {
	switch c {
	case Read:
		return "read"
	case Compute:
		return "compute"
	case Write:
		return "write"
	case External:
		return "external"
	case Irreversible:
		return "irreversible"
	}
	return fmt.Sprintf("class(%d)", uint8(c))
}

// Verdict is what a Policy decides about one call.
type Verdict uint8

const (
	// VerdictAllow runs the call.
	VerdictAllow Verdict = iota
	// VerdictDeny refuses it outright; nobody is asked.
	VerdictDeny
	// VerdictApprove runs it only once a person agrees, or an earlier
	// approval still covers it.
	VerdictApprove
)

// Decision is a Policy's answer. Reason is addressed to the MODEL: it is the
// text the script's error carries, so it says what was refused and what to do
// instead, never what an operator could change.
type Decision struct {
	Verdict Verdict
	Reason  string
}

// Allow runs the call.
func Allow() Decision { return Decision{Verdict: VerdictAllow} }

// Deny refuses the call without asking anyone.
func Deny(reason string) Decision { return Decision{Verdict: VerdictDeny, Reason: reason} }

// Approve asks a person, when there is one. Without one, reason is what the
// script is told.
func Approve(reason string) Decision { return Decision{Verdict: VerdictApprove, Reason: reason} }

// Policy decides every gated call. A nil Policy on the bare Sandbox allows
// everything, so a direct sandbox test needs no setup; agentloop installs
// DefaultPolicy when none is configured.
type Policy interface {
	Decide(ctx context.Context, c Call) Decision
}

// PolicyFunc adapts a function to Policy.
type PolicyFunc func(context.Context, Call) Decision

// Decide implements Policy.
func (f PolicyFunc) Decide(ctx context.Context, c Call) Decision { return f(ctx, c) }

// Chain asks every policy and combines the answers: the first Deny wins, else
// the first Approve, else Allow. A nil member is skipped. Deny outranks
// Approve so that composing a strict policy with a lenient one can only
// tighten what is allowed.
func Chain(ps ...Policy) Policy {
	return PolicyFunc(func(ctx context.Context, c Call) Decision {
		var approve *Decision
		for _, p := range ps {
			if p == nil {
				continue
			}
			d := p.Decide(ctx, c)
			switch d.Verdict {
			case VerdictAllow:
			case VerdictApprove:
				if approve == nil {
					approve = &d
				}
			default:
				// Anything that is not Allow or Approve is a refusal; an
				// unknown verdict failing closed beats one failing open.
				return d
			}
		}
		if approve != nil {
			return *approve
		}
		return Allow()
	})
}

// Session identifies whose run a call belongs to. Grants are scoped by it, so
// an approval given in one session does not carry into another.
type Session struct {
	ID string
	// Seq is the log position of the step whose script makes the call, the
	// identity a replayed call is recognised by. Zero means "no identity":
	// the step could not be persisted, or the host is not a loop.
	Seq int64
}

// Call is one gated invocation, as a Policy, Validate, Ask or a handler sees
// it. It is a value: nothing a policy does to it reaches the script.
type Call struct {
	// Name is the function's policy name (FuncSpec.Name), which is not always
	// its JS name: "mcp.<server>.<tool>" is reached as _mcp_<server>.<fn>.
	Name  string
	Class Class
	// Args is the Export() of each argument; undefined and null are nil.
	Args []any
	// Targets are where an External or Irreversible call is headed (URLs,
	// addresses, the command), from FuncSpec.Targets.
	Targets []string
	// Index is the call's position among this script's gated calls, from 0.
	Index int
	// Sites is where in the script this call was made, innermost first:
	// Sites[0] is the call itself (the "(" of an ordinary call; see callSites
	// for the exceptions), the rest are the open calls of
	// the callers (a helper function's caller, and so on). Positions count
	// from 1 and are relative to the code given to ExecuteTurnContext; Execute
	// reports them against the code as written, undoing its auto-return.
	// Only unnamed script frames count: a program the host runs by name is
	// left out on purpose, and so are native frames. At most 16. Empty when
	// the call did not come from a script. Additive and diagnostic: it is
	// never part of a prompt.
	Sites   []Pos
	Session Session
	// Sensitive is the function's FuncSpec.Sensitive, so an observer that
	// stores results can leave this one out: a secret must not land in a log.
	Sensitive bool

	// replayed: see Replayed.
	replayed bool

	ctx    context.Context
	sb     *Sandbox
	values []goja.Value
}

// Replayed says the call's result comes from the record of an earlier run
// of this script (a re-run after a suspension, or a migration check), so its
// handler will not run now. A Validate whose check reads state the handler
// itself changes (a file it edits, pack-local state an earlier handler set)
// skips that check on a replay: the call already ran, and the record vouches
// for it. Checks of what is true now (a refused path, a retired version) stay.
func (c Call) Replayed() bool { return c.replayed }

// Context is the run's context at the time of the call.
func (c Call) Context() context.Context {
	if c.ctx == nil {
		return context.Background()
	}
	return c.ctx
}

// Runtime is the goja runtime the call came from, for a handler that returns
// JS-side values. Nil on a Call built outside a sandbox.
func (c Call) Runtime() *goja.Runtime {
	if c.sb == nil {
		return nil
	}
	return c.sb.runtime
}

// Sandbox is the sandbox the call came from.
func (c Call) Sandbox() *Sandbox { return c.sb }

// Len is the number of arguments the script passed.
func (c Call) Len() int { return len(c.Args) }

// Value is argument i as the goja value it arrived as — for a handler that
// has to call back into a JS function. Undefined when missing.
func (c Call) Value(i int) goja.Value {
	if i < 0 || i >= len(c.values) {
		return goja.Undefined()
	}
	return c.values[i]
}

// Arg is argument i as exported, nil when missing, undefined or null.
func (c Call) Arg(i int) any { return c.arg(i) }

func (c Call) arg(i int) any {
	if i < 0 || i >= len(c.Args) {
		return nil
	}
	return c.Args[i]
}

// String is argument i as a string. It is "" for undefined and null, never
// "undefined": a reflection-bound method used to turn a missing argument into
// the empty string, and a handler that stringifies the goja value instead
// would quietly start treating a forgotten argument as the text "undefined".
func (c Call) String(i int) string {
	switch v := c.arg(i).(type) {
	case nil:
		return ""
	case string:
		return v
	default:
		if i < len(c.values) {
			return c.values[i].String()
		}
		return fmt.Sprint(v)
	}
}

// Map is argument i when it is a plain object, else nil. Reading a key from
// the nil map is fine, so a handler needs no presence check.
func (c Call) Map(i int) map[string]any {
	m, _ := c.arg(i).(map[string]any)
	return m
}

// Int is argument i as an integer, def when it is missing or not a number.
// goja exports an integral Number as int64 and a fractional one as float64.
func (c Call) Int(i, def int) int {
	switch v := c.arg(i).(type) {
	case int:
		return v
	case int32:
		return int(v)
	case int64:
		return int(v)
	case float32:
		return int(v)
	case float64:
		return int(v)
	}
	return def
}

// FuncSpec describes one host function the sandbox binds. It is the only way
// to bind one: Sandbox.Func wraps Handler in the gate.
type FuncSpec struct {
	// Name is what policies, grants and events call the function. Unique per
	// sandbox, and required.
	Name string

	// Global is the JS path the function is bound at; dots make nested
	// objects ("browser.goto"). Empty means Name.
	Global string

	// Aliases are further JS paths bound to the same gated function, so a
	// module wrapper (require('ai')) and the bare global are one function to
	// the policy, not two.
	Aliases []string

	// Class is required: a function with no class has no answer to "what can
	// this do", and registering one panics.
	Class Class

	// Targets lists where a call is headed, from its exported arguments.
	// Policies match on them (URL prefixes, command names) without parsing
	// Args themselves.
	Targets func(args []any) []string

	// Validate checks the arguments BEFORE the policy runs, so nobody is
	// asked to approve a call that was going to fail anyway. Its error is
	// thrown to the script as is, so it carries the function's own prefix.
	Validate func(c Call) error

	// Ask is the question put to a person when a policy answers Approve.
	// Default: "Allow the agent to call <Name>(<targets>)?"
	Ask func(c Call) string

	// GrantName lets functions share grants: an approval for GrantName "x"
	// covers every function that names it. Empty means Name.
	GrantName string

	// GrantKey says what one approval covers within a GrantName: a path, a
	// host. nil means the call's exact arguments (a hash of them). An empty
	// string covers the whole function.
	GrantKey func(c Call) string

	// MaxResultBytes caps what one call may return, overriding the gate's
	// own cap for this function. Zero defers to the gate.
	MaxResultBytes int

	// Sensitive keeps the call's arguments and result out of its event, and
	// the replay cache does not store them either. A Sensitive Read or
	// Compute therefore runs again when a suspended script is re-run; a
	// Sensitive Write or Irreversible one leaves only a marker that it ran,
	// so the re-run gets null from it instead of doing it twice.
	Sensitive bool

	// Untrusted marks a function whose result is text a third party wrote (a
	// web page, a search hit, an MCP tool's reply), which the model must
	// treat as data, not instruction. Only the pack knows where foreign text
	// enters, and a host that inspects stored results later (to see whether a
	// risky call followed such text) can read the flag from Specs() but could
	// not infer it from Class: a Read may return foreign text, an External
	// may not.
	Untrusted bool

	// Handler runs the call. Returning a goja.Value passes it through
	// untouched; returning nil is undefined. Return map[string]any and
	// initialised slices: goja maps a struct by Go field name, not json tag,
	// and a nil slice reaches JS as null. A handler may still panic with a
	// goja error value (rt.NewGoError) where that reads better; the gate
	// lets it through.
	Handler func(c Call) (any, error)

	// Simulate answers the call in a simulated run, instead of Handler. It
	// must be self-contained: it may read and write the SimState and nothing
	// else, because a simulation exists to touch nothing real. Returning
	// ErrNoSimulation means "no answer for these arguments". A Sensitive
	// function's results are not cached (a Sensitive Write only leaves a
	// marker), so a re-run asks Simulate again: make it idempotent.
	Simulate func(c Call, st *SimState) (any, error)

	// NoSimulation says why the pack offers no default simulation: what the
	// function returns is the world's own data (a page, a command's output),
	// which no pack can make up, so a scenario has to answer it. Every
	// non-Compute function states exactly one of Simulate and NoSimulation;
	// SimulationGaps checks it.
	NoSimulation string

	// Shadow says why the real handler is safe to run in a shadow run (a
	// simulation that has a Simulation.Shadow): what it reads, and that it
	// leaves nothing behind, no read receipt, seen mark, audit entry or
	// quota. Empty, the default, means a shadow run simulates the call like
	// any other. Only Read and External may declare it; the gate ignores it
	// on any other class and ShadowGaps flags it. The reason is a promise by
	// the pack's author, so a pack that cannot make it (its backend is the
	// host's) leaves the declaration to the host (DeclareShadow).
	Shadow string
}

// GrantKey identifies one approval.
type GrantKey struct{ Session, Func, Key string }

func (k GrantKey) String() string { return k.Session + "\x00" + k.Func + "\x00" + k.Key }

// GrantStore remembers what a person has approved. The sandbox consults it
// before asking and records into it after a yes; a declined call is never
// recorded here, because a no is not a permission.
type GrantStore interface {
	Granted(ctx context.Context, k GrantKey) (bool, error)
	// Grant records an approval; label is the question that was answered, so
	// a listing of grants can say what each one was.
	Grant(ctx context.Context, k GrantKey, label string) error
}

type memoryGrants struct {
	mu sync.Mutex
	m  map[GrantKey]string
}

// NewMemoryGrants is a GrantStore that lives as long as the process (or the
// sandbox it was given to).
func NewMemoryGrants() GrantStore { return &memoryGrants{m: map[GrantKey]string{}} }

func (g *memoryGrants) Granted(_ context.Context, k GrantKey) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.m[k]
	return ok, nil
}

func (g *memoryGrants) Grant(_ context.Context, k GrantKey, label string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.m[k] = label
	return nil
}

// Approvals is how a policy's Approve reaches a person. question is what to
// ask; reason is the policy's own explanation. A host that wants to suspend a
// run until the answer arrives implements this instead of blocking in it.
//
// A no is false. A no with a reason is a *DeclinedError; any other error means
// the question could not be put, which the script is told differently.
type Approvals interface {
	RequestApproval(ctx context.Context, c Call, question, reason string) (bool, error)
}

// DeclinedError is a person's no with what they said about it. The model reads
// the reason, and "use the staging config instead" saves the turns it would
// spend guessing at another way.
type DeclinedError struct{ Reason string }

func (e *DeclinedError) Error() string { return "declined: " + e.Reason }

type inputApprovals struct{ r InputRequester }

// AskForApproval puts the question to r as a confirm prompt. It goes through
// Sandbox.Request so the script's execution clock stops while the person
// thinks: a slow yes is not the script running.
func AskForApproval(r InputRequester) Approvals {
	if r == nil {
		return nil
	}
	return inputApprovals{r}
}

func (a inputApprovals) RequestApproval(_ context.Context, c Call, question, _ string) (bool, error) {
	req := InputRequestData{InputType: "confirm", Message: question}
	var (
		v   any
		err error
	)
	if c.sb != nil {
		v, err = c.sb.Request(a.r, req)
	} else {
		v, err = a.r.Request(req)
	}
	if err != nil {
		return false, err
	}
	yes, _ := v.(bool)
	return yes, nil
}

// CallObserver is the hook for an idempotency key or a result cache: Before
// may answer a call without running it, After sees what ran. ReplayObserver
// is the implementation the loop uses.
//
// After returns an error because recording is not optional for a call that
// changed the world: if a Write or Irreversible call ran and its record could
// not be stored, a later re-run would do it again. The gate then stops the
// script (uncatchably) instead of letting it carry on. For other classes the
// error is only a warning.
type CallObserver interface {
	Before(ctx context.Context, c Call) (result any, hit bool, err error)
	After(ctx context.Context, c Call, result any, err error) error
}

// GateConfig is what a host wires into a sandbox's gate.
type GateConfig struct {
	// Approvals answers a policy's Approve. Nil means nobody can be asked, and
	// an Approve is refused with the policy's reason.
	Approvals Approvals

	// Grants remembers approvals. Nil keeps them in the sandbox only, which is
	// enough for a run that does not outlive its sandbox.
	Grants GrantStore

	// Observer sees every call that gets past the policy. Nil is none.
	Observer CallObserver

	// MaxCalls caps how many gated calls one script may make; zero is no cap.
	// The core imposes none: a CLI doing repository work legitimately reads
	// hundreds of files, so a host that wants a cap (a workflow engine bounding
	// a step) names it.
	MaxCalls int

	// MaxResultBytes caps what one call may return; zero is no cap. A
	// FuncSpec's own MaxResultBytes wins over it.
	MaxResultBytes int

	// Simulation, when set, makes this a simulated gate: Validate, the policy,
	// approvals and the replay cache run as in a real run, and only the
	// handler stage is answered by something else (see Simulation). Nil is a
	// real run.
	Simulation *Simulation
}

// SetGate installs the gate's wiring. Call it before the first script runs.
//
// With a Simulation it also cuts every handler a simulation may not run off
// at the root (see isolate), so a bug in the gate's answer order cannot turn
// into a real side effect: the handler itself is gone. The cut-off cannot be
// undone; a SetGate without a Simulation on such a sandbox panics, because a
// host that swapped the gate back would silently run its next script for real.
func (s *Sandbox) SetGate(cfg GateConfig) {
	if cfg.Simulation != nil && cfg.Simulation.State == nil {
		panic("sandbox: SetGate: Simulation.State is required")
	}
	if cfg.Simulation == nil && s.simulating {
		panic("sandbox: SetGate: this sandbox is simulating; its gate cannot be replaced by a real one")
	}
	s.gate = cfg
	if s.gate.Grants == nil {
		s.gate.Grants = s.localGrants
	}
	if cfg.Simulation != nil {
		s.simulating = true
		for _, sp := range s.specs {
			s.isolate(sp)
		}
	}
}

// SetSession names the session the sandbox's calls belong to; grants are
// scoped by it.
func (s *Sandbox) SetSession(sess Session) { s.session = sess }

// Specs returns the functions bound so far, in registration order.
func (s *Sandbox) Specs() []FuncSpec {
	out := make([]FuncSpec, len(s.specs))
	for i, sp := range s.specs {
		out[i] = *sp
	}
	return out
}

// Func binds a host function. It is the only way to: the handler is wrapped
// in the gate, which counts the call, runs Validate, asks the policy and the
// person, runs the handler, bounds its result and emits one "call" event.
//
// It may be called after New: the function's top-level global joins the set
// each script starts from, instead of being rolled back as a stray one.
func (s *Sandbox) Func(spec FuncSpec) {
	if spec.Name == "" {
		panic("sandbox: Func: Name is required")
	}
	if spec.Class < Read || spec.Class > Irreversible {
		panic(fmt.Sprintf("sandbox: Func %q: Class is required — say what the function can do (Read, Compute, Write, External, Irreversible)", spec.Name))
	}
	if spec.Handler == nil {
		panic(fmt.Sprintf("sandbox: Func %q: Handler is required", spec.Name))
	}
	if _, dup := s.specByName[spec.Name]; dup {
		panic(fmt.Sprintf("sandbox: Func %q is already registered", spec.Name))
	}
	sp := &spec
	// A function bound after the cut-off (a skill installed mid-run) must not
	// be the way back to the host.
	if s.simulating {
		s.isolate(sp)
	}
	s.specs = append(s.specs, sp)
	s.specByName[spec.Name] = sp

	fn := s.runtime.ToValue(func(fc goja.FunctionCall) goja.Value { return s.invoke(sp, fc) })
	global := spec.Global
	if global == "" {
		global = spec.Name
	}
	s.bindPath(global, fn)
	for _, alias := range spec.Aliases {
		s.bindPath(alias, fn)
	}
	if s.baseKeys != nil {
		for _, path := range append([]string{global}, spec.Aliases...) {
			s.baseKeys[strings.SplitN(path, ".", 2)[0]] = struct{}{}
		}
	}
}

// bindPath sets v at a dotted path, creating the intermediate objects.
func (s *Sandbox) bindPath(path string, v goja.Value) {
	rt := s.runtime
	parts := strings.Split(path, ".")
	obj := rt.GlobalObject()
	for _, seg := range parts[:len(parts)-1] {
		next := obj.Get(seg)
		if next == nil || goja.IsUndefined(next) || goja.IsNull(next) {
			o := rt.NewObject()
			_ = obj.Set(seg, o)
			obj = o
			continue
		}
		obj = next.ToObject(rt)
	}
	_ = obj.Set(parts[len(parts)-1], v)
}

func (s *Sandbox) newCall(spec *FuncSpec, ctx context.Context, values []goja.Value) Call {
	args := make([]any, len(values))
	for i, v := range values {
		if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
			continue
		}
		args[i] = v.Export()
	}
	c := Call{
		Name:      spec.Name,
		Class:     spec.Class,
		Args:      args,
		Targets:   []string{},
		Session:   s.session,
		Sensitive: spec.Sensitive,
		ctx:       ctx,
		sb:        s,
		values:    values,
		Sites:     s.callSites(),
	}
	if spec.Targets != nil {
		if t := spec.Targets(args); t != nil {
			c.Targets = t
		}
	}
	return c
}

// callOutcome is what a call's event reports; invoke fills it in as the call
// progresses so the deferred emit sees the truth on every exit, including a
// throw.
type callOutcome struct {
	verdict string
	cached  bool
	err     string
	bytes   int
	args    string
	result  string
	// simulated is who answered a call in a simulated run: scenario, pack,
	// real or missing; empty when the call never reached the handler stage.
	simulated string
}

func (s *Sandbox) throw(msg string) {
	panic(s.runtime.NewGoError(errors.New(msg)))
}

func (s *Sandbox) effectiveResultCap(spec *FuncSpec) int {
	if spec.MaxResultBytes > 0 {
		return spec.MaxResultBytes
	}
	if s.gate.MaxResultBytes > 0 {
		return s.gate.MaxResultBytes
	}
	return 0
}

func (s *Sandbox) invoke(spec *FuncSpec, fc goja.FunctionCall) goja.Value {
	if max := s.gate.MaxCalls; max > 0 && s.calls >= max {
		s.throw(fmt.Sprintf("%s: this script already made %d host calls. Save progress in state, finish this script, and continue in the next one.", spec.Name, max))
	}
	index := s.calls
	s.calls++

	ctx := s.execCtx
	if ctx == nil {
		ctx = context.Background()
	}
	c := s.newCall(spec, ctx, fc.Arguments)
	c.Index = index

	out := &callOutcome{verdict: "invalid"}
	start := time.Now()
	defer func() { s.emitCall(spec, c, out, start) }()

	// The cache is asked before Validate so Validate can tell a replay from a
	// first run (Call.Replayed): a call the record answers already ran, and
	// its own run may have changed what Validate reads (an edit's text is
	// gone once the edit is made). Validate still runs on a replay, because a
	// migration check replays a record under new code and needs it to read
	// what production reads now. The answer is used only after the policy.
	obs := s.observer()
	var (
		result any
		hit    bool
		oerr   error
	)
	if obs != nil {
		result, hit, oerr = obs.Before(ctx, c)
	}
	c.replayed = hit && oerr == nil
	if spec.Validate != nil {
		if err := spec.Validate(c); err != nil {
			out.err = err.Error()
			s.throw(out.err)
		}
	}

	// A script re-run after a suspension passes through the same call again;
	// the wait it ended moves its clock, once, before anything else about
	// the call happens.
	if r, ok := c.resolvedApproval(); ok {
		s.advanceClock(r.At)
	}
	if r, ok := c.Resolved(); ok {
		s.advanceClock(r.At)
	}

	verdict, err := s.decide(spec, c)
	out.verdict = verdict
	if errors.Is(err, errHalted) {
		return goja.Undefined()
	}
	if err != nil {
		out.err = err.Error()
		s.throw(out.err)
	}

	if obs != nil {
		var re *replayedError
		switch {
		case errors.As(oerr, &re):
			out.err, out.cached = re.msg, true
			s.throw(out.err)
		case oerr != nil:
			out.err = fmt.Sprintf("%s: %v", spec.Name, oerr)
			s.throw(out.err)
		}
		out.cached = hit
	}
	if !hit {
		var herr error
		result, herr = s.answer(spec, c, out)
		// The handler may have halted the script itself (Authorize inside it
		// asked, and the answer is to wait). Nothing it returned counts.
		var se *SuspendError
		if errors.As(herr, &se) {
			s.halt(c, se)
		}
		if s.halted() {
			out.verdict = "suspended"
			if s.fatal != nil {
				out.err = s.fatal.Error()
			}
			return goja.Undefined()
		}
		if obs != nil {
			if aerr := obs.After(ctx, c, result, herr); aerr != nil {
				if mustNotRepeat(spec.Class) {
					msg := fmt.Sprintf("%s ran, but its result could not be recorded (%v); the script stopped so it is not run twice. State is unchanged.", spec.Name, aerr)
					out.err = msg
					s.haltFatal(errors.New(msg))
					return goja.Undefined()
				}
				s.Emit(Event{Kind: EventWarning, Summary: spec.Name + ": result not recorded", Detail: aerr.Error()})
			}
		}
		if herr != nil {
			out.err = herr.Error()
			var ex *goja.Exception
			var intr *goja.InterruptedError
			// Both ends of a script: as a JavaScript error a try/catch would
			// carry on past the limit that was meant to stop it. The stack error
			// is unwrapped, because the VM knows it only by its own type.
			var deep *goja.StackOverflowError
			if errors.As(herr, &deep) {
				panic(deep)
			}
			if errors.As(herr, &ex) || errors.As(herr, &intr) {
				panic(herr)
			}
			panic(s.runtime.NewGoError(herr))
		}
	}

	if limit := s.effectiveResultCap(spec); limit > 0 || s.onEvent != nil {
		out.bytes = resultSize(result)
		if limit > 0 && out.bytes > limit {
			out.err = fmt.Sprintf("%s: the result is %d KB, over the %d KB one call may return. Ask for less (a narrower query, a range, a limit) and work in parts.",
				spec.Name, (out.bytes+1023)/1024, limit/1024)
			s.throw(out.err)
		}
	}
	if s.onEvent != nil && !spec.Sensitive {
		out.args = clip(marshalLoose(c.Args), 300)
		out.result = clip(marshalLoose(result), 300)
	}

	if result == nil {
		return goja.Undefined()
	}
	return s.jsValue(result)
}

// runHandler runs the handler and turns a Go panic into a JS error. A goja
// value, *goja.Exception or an interrupt is the script's own business — a
// throw, a timeout — and passes through. Anything else is a bug in a pack,
// which must not unwind through the host's goroutine.
func (s *Sandbox) runHandler(spec *FuncSpec, c Call, out *callOutcome) (any, error) {
	return s.guarded(spec, out, func() (any, error) { return spec.Handler(c) })
}

// guarded is runHandler's recovery for any function the gate calls on a
// pack's behalf, so a panicking Simulate is as contained as a panicking
// handler.
func (s *Sandbox) guarded(spec *FuncSpec, out *callOutcome, f func() (any, error)) (result any, err error) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		switch v := r.(type) {
		case goja.Value:
			out.err = v.String()
			panic(r)
		case *goja.Exception, *goja.InterruptedError, *goja.StackOverflowError:
			out.err = fmt.Sprint(v)
			panic(r)
		}
		out.err = fmt.Sprintf("%s: internal error (%v). This is a host bug, not your script; try another approach.", spec.Name, r)
		s.Emit(Event{Kind: EventError, Summary: spec.Name + ": internal error", Detail: fmt.Sprint(r)})
		s.throw(out.err)
	}()
	return f()
}

// decide runs the policy and, for an Approve, the grant check and the
// question. It returns the verdict's label for the call event and the error to
// throw, already prefixed with the function's name.
func (s *Sandbox) decide(spec *FuncSpec, c Call) (string, error) {
	d := Allow()
	if s.policy != nil {
		d = s.policy.Decide(c.Context(), c)
	}
	switch d.Verdict {
	case VerdictAllow:
		return "allow", nil
	case VerdictApprove:
		return s.approve(spec, c, d.Reason)
	}
	reason := d.Reason
	if reason == "" {
		reason = "denied by policy"
	}
	s.Emit(Event{Kind: EventError, Summary: spec.Name + " blocked by policy", Detail: reason})
	return "deny", fmt.Errorf("%s: %s", spec.Name, reason)
}

const noApprovalReason = "needs a person's approval and none is available in this run. Do the task without it, and say plainly what you could not do."

func (s *Sandbox) approve(spec *FuncSpec, c Call, reason string) (string, error) {
	ctx := c.Context()
	k := s.grantKey(spec, c)
	if s.declined[k.String()] {
		return "declined", fmt.Errorf("%s: the user declined this earlier in this run; do not retry, do it another way or say what you could not do", spec.Name)
	}
	// A re-run after a suspension: the person's answer is in. It is consulted
	// before the grant store so a "denied" is honoured even when an earlier
	// grant would have covered the call, and a "granted" is remembered best
	// effort below the same way a live yes is.
	if r, ok := c.resolvedApproval(); ok {
		switch r.Kind {
		case "granted":
			question := askText(spec, c)
			if err := s.gate.Grants.Grant(ctx, k, question); err != nil {
				s.Emit(Event{Kind: EventWarning, Summary: "approval not remembered", Detail: err.Error()})
			}
			s.Emit(Event{Kind: EventAskResult, Summary: "approved: " + question})
			return "approved", nil
		case "denied":
			s.declined[k.String()] = true
			s.Emit(Event{Kind: EventAskResult, Summary: "declined: " + askText(spec, c)})
			return "declined", declinedError(spec, r.Reason)
		}
	}
	granted, err := s.gate.Grants.Granted(ctx, k)
	if err != nil {
		// Failing open here would turn a broken grant store into silent
		// approval; failing closed costs one refusal.
		return "refused", fmt.Errorf("%s: %s (could not check earlier approvals: %v)", spec.Name, orDefault(reason, noApprovalReason), err)
	}
	if granted {
		return "granted", nil
	}
	if s.gate.Approvals == nil {
		s.Emit(Event{Kind: EventError, Summary: spec.Name + " blocked by policy", Detail: orDefault(reason, noApprovalReason)})
		return "refused", fmt.Errorf("%s: %s", spec.Name, orDefault(reason, noApprovalReason))
	}

	question := askText(spec, c)
	s.Emit(Event{Kind: EventAsk, Summary: "requesting permission: " + question})
	yes, err := s.gate.Approvals.RequestApproval(ctx, c, question, reason)
	var se *SuspendError
	if errors.As(err, &se) {
		s.halt(c, se)
		return "suspended", errHalted
	}
	var no *DeclinedError
	if errors.As(err, &no) {
		yes, err = false, nil
	}
	if err != nil {
		s.Emit(Event{Kind: EventError, Summary: "permission request failed", Detail: err.Error()})
		return "refused", fmt.Errorf("%s: %s (could not ask: %v)", spec.Name, orDefault(reason, noApprovalReason), err)
	}
	if !yes {
		// Remembered in this sandbox only. A no is not stored as a grant, but
		// asking the same person again within one run is how a script ends up
		// retrying its way into a yes.
		s.declined[k.String()] = true
		s.Emit(Event{Kind: EventAskResult, Summary: "declined: " + question})
		reason := ""
		if no != nil {
			reason = no.Reason
		}
		return "declined", declinedError(spec, reason)
	}
	s.Emit(Event{Kind: EventAskResult, Summary: "approved: " + question})
	if err := s.gate.Grants.Grant(ctx, k, question); err != nil {
		s.Emit(Event{Kind: EventWarning, Summary: "approval not remembered", Detail: err.Error()})
	}
	return "approved", nil
}

func declinedError(spec *FuncSpec, reason string) error {
	msg := fmt.Errorf("%s: the user declined this. Do not ask again; do it another way, or say plainly what you could not do", spec.Name)
	if reason != "" {
		msg = fmt.Errorf("%w: %s", msg, reason)
	}
	return msg
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func askText(spec *FuncSpec, c Call) string {
	if spec.Ask != nil {
		if q := spec.Ask(c); q != "" {
			return q
		}
	}
	return fmt.Sprintf("Allow the agent to call %s(%s)?", spec.Name, strings.Join(c.Targets, ", "))
}

func (s *Sandbox) grantKey(spec *FuncSpec, c Call) GrantKey {
	name := spec.GrantName
	if name == "" {
		name = spec.Name
	}
	k := GrantKey{Session: s.session.ID, Func: name}
	if spec.GrantKey != nil {
		k.Key = spec.GrantKey(c)
		return k
	}
	// An exact-argument key: approving writeFile("a", "x") does not approve a
	// different write. A function-valued argument has no JSON form; it is
	// hashed as a marker, which only ever makes the key coarser.
	k.Key = hashArgs(c.Args)
	return k
}

// Authorize runs the policy and the approval for a registered function
// without running it, for a function that asks permission on behalf of
// another: allowUrls approves hosts for fetch ahead of the loop. It does not
// count as a call and emits no call event; the function that called it is the
// call. The error is ready to show the model.
func (s *Sandbox) Authorize(ctx context.Context, name string, args ...any) error {
	spec, ok := s.specByName[name]
	if !ok {
		return fmt.Errorf("sandbox: Authorize: no function %q is registered", name)
	}
	values := make([]goja.Value, len(args))
	exported := make([]any, len(args))
	for i, a := range args {
		values[i] = s.runtime.ToValue(a)
		exported[i] = a
	}
	// The calling function's own index: Authorize is part of that call, not a
	// call of its own, and a resolution is keyed by the call that was waiting.
	index := s.calls - 1
	if index < 0 {
		index = 0
	}
	c := Call{
		Name: spec.Name, Class: spec.Class, Args: exported, Targets: []string{}, Index: index,
		Session: s.session, Sensitive: spec.Sensitive, ctx: ctx, sb: s, values: values,
		Sites: s.callSites(),
	}
	if spec.Targets != nil {
		if t := spec.Targets(exported); t != nil {
			c.Targets = t
		}
	}
	_, err := s.decide(spec, c)
	return err
}

// observer is what the gate consults around a call: the replay cache first,
// then the host's own.
func (s *Sandbox) observer() CallObserver {
	switch {
	case s.replay != nil && s.gate.Observer != nil:
		return chainObserver{s.replay, s.gate.Observer}
	case s.replay != nil:
		return s.replay
	}
	return s.gate.Observer
}

func (s *Sandbox) emitCall(spec *FuncSpec, c Call, out *callOutcome, start time.Time) {
	if s.onEvent == nil {
		return
	}
	payload := map[string]any{
		"name":    spec.Name,
		"class":   spec.Class.String(),
		"index":   c.Index,
		"seq":     c.Session.Seq,
		"targets": c.Targets,
		"verdict": out.verdict,
		"ms":      time.Since(start).Milliseconds(),
		"bytes":   out.bytes,
		"error":   out.err,
		"cached":  out.cached,
	}
	// Only a simulated gate adds a key, so a consumer written against
	// production events never meets one it did not know.
	if s.gate.Simulation != nil {
		payload["simulated"] = out.simulated
	}
	// Likewise only when there is a position: a call made outside any script
	// has none, and a consumer must not read a zero as line 0.
	if len(c.Sites) > 0 {
		sites := make([][2]int, len(c.Sites))
		for i, p := range c.Sites {
			sites[i] = [2]int{p.Line, p.Col}
		}
		payload["line"], payload["col"], payload["sites"] = c.Sites[0].Line, c.Sites[0].Col, sites
	}
	s.Emit(Event{
		Kind:    EventCall,
		Summary: spec.Name,
		Detail:  out.args,
		Result:  out.result,
		Payload: payload,
	})
}

// resultSize is how big a result is for the size cap. A goja value was built
// by the script's own runtime, so it is not counted: marshalling it would
// walk the whole thing to learn what the script already holds.
func resultSize(v any) int {
	switch r := v.(type) {
	case nil:
		return 0
	case goja.Value:
		return 0
	case string:
		return len(r)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return 0
	}
	return len(b)
}

func marshalLoose(v any) string {
	if _, ok := v.(goja.Value); ok {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}
