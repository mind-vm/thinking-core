// Package sandbox is agentloop's JS executor — a goja sandbox the model
// writes its scripts against, one capability per registered
// Pack.
package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/dop251/goja"
)

// LogEntry is a captured log() call retained for the current Execute
// call so we can surface the joined log lines as the return value when
// the script didn't produce one.
type LogEntry struct {
	Message string
	Time    time.Time
}

// Sandbox wraps a Goja JavaScript runtime with registered Packs.
//
// Construction order matters: New() registers core primitives first,
// then each Pack in order, then snapshots the globalThis key set as
// baseKeys. Every Execute()/ExecuteTurn() rolls globalThis back to
// baseKeys before running the next script — cross-turn working memory
// lives in the threaded `state` (ExecuteTurn) or chat history, never in
// stray globals.
type Sandbox struct {
	runtime       *goja.Runtime
	logs          []LogEntry
	helpEntries   map[string]string
	packs         []Pack
	execTimeout   time.Duration
	maxLogBytes   int // 0 = DefaultMaxLogBytes, negative = uncapped
	maxStateBytes int // 0 = DefaultMaxStateBytes, negative = uncapped
	onEvent       OnEvent
	requireCache  map[string]goja.Value // cached require() results per session
	skillCode     map[string]string     // name → JS code, looked up by require()
	policy        Policy                // nil = allow everything; see gate.go
	gate          GateConfig
	localGrants   GrantStore // grants when the host wires none; per sandbox
	session       Session
	specs         []*FuncSpec
	specByName    map[string]*FuncSpec
	calls         int               // gated calls made by the running script
	site          siteBase          // reads call positions back into the caller's code
	siteBuf       []goja.StackFrame // reused by callSites
	declined      map[string]bool   // approvals a person refused during this sandbox's life
	execCtx       context.Context   // the running script's context; nil outside Execute
	answered      bool              // answer() was called during this Execute
	answerText    string            // the value passed to answer(), stringified
	corePrompt    string            // replaces defaultCorePrompt when set
	blocks        []string          // the reply's data blocks, injected as `blocks` next turn
	userOutput    bool              // print/done/exit are the user channel; see EnableUserOutput
	printed       []string          // print() output for the user, across scripts
	doneCalled    bool              // done() or exit() was called during this ExecuteTurn
	doneMessage   string            // the message passed to done() or exit()
	turnEffects   []string          // file writes and commands this script made; see TurnEffects
	exitGuard     func() error      // consulted by done()/exit(); see SetExitGuard
	// console state, scoped to the runtime's lifetime (a turn): counters for
	// console.count, start times for console.time, and the current group nesting
	// depth for console.group/groupEnd indentation.
	consoleCounts map[string]int
	consoleTimers map[string]time.Time
	consoleGroup  int
	// baseKeys is the set of globalThis keys that exist after core
	// primitives + packs are registered. Each Execute() resets any key
	// not in this set — see resetGlobals(). Stray state on globalThis
	// from one Execute should not survive into the next.
	baseKeys map[string]struct{}

	// pendingDet is consumed by the next execution; clockBase is where its
	// virtual clock starts. See determinism.go.
	pendingDet *Determinism
	clockBase  time.Time
	detActive  bool  // a Determinism is installed for the running execution
	detTicks   int64 // clock reads so far in it; see advanceClock
	// Suspending: pendingRes becomes resolutions for one execution;
	// suspension and fatal are why the running script was halted. See
	// suspend.go.
	pendingRes  map[int]Resolution
	resolutions map[int]Resolution
	// pendingApp and approvals are the same for the approval stage of a call
	// (a person's yes or no), kept apart because one call index can wait
	// twice: for approval, then in its handler for something else.
	pendingApp map[int]Resolution
	approvals  map[int]Resolution
	suspension *Suspension
	fatal      error
	replay     CallObserver // set by SetReplayCache; consulted before gate.Observer
	// simulating is sticky: once a gate with a Simulation was installed, no
	// later SetGate may take it away (see SetGate).
	simulating bool
	// stringify is the runtime's own JSON.stringify, taken before any
	// script runs: a script that reassigns JSON must not change how its
	// state is saved.
	stringify goja.Callable
	// parseJSON is JSON.parse taken the same way, for hydrating state.
	parseJSON goja.Callable
	// objectProto is Object.prototype, to tell a plain object from a class
	// instance when saveState looks for values JSON cannot keep.
	objectProto *goja.Object
	// stateVal is what the global `state` reads. The global is an accessor
	// defined in New, not a plain property: see defineState.
	stateVal goja.Value
	// notices are model-visible remarks about the turn that are not errors
	// (a Map in state saved as {}); the loop collects them with TakeNotices.
	notices []string
	// clock is the running execution's timeout; nil outside Execute and when
	// the timeout is disabled. Only the goroutine running the script touches
	// the field; the clock itself is safe against its own timer goroutine.
	clock *execClock
}

// New creates a fresh Sandbox with core primitives and the given Packs.
//
// Core primitives (log / print / console / text / plan / step /
// parseUrl) are always registered first. Each Pack's Funcs are then bound and
// its Install called, in order, and its HelpEntries are merged into the help
// system.
func New(packs ...Pack) *Sandbox {
	rt := goja.New()
	s := &Sandbox{
		runtime:      rt,
		helpEntries:  make(map[string]string),
		execTimeout:  120 * time.Second,
		requireCache: make(map[string]goja.Value),
		skillCode:    make(map[string]string),
		specByName:   make(map[string]*FuncSpec),
		declined:     make(map[string]bool),
	}
	s.localGrants = NewMemoryGrants()
	s.gate.Grants = s.localGrants

	// Core primitives — always present.
	s.registerCorePrimitives()
	s.stringify, _ = goja.AssertFunction(rt.Get("JSON").ToObject(rt).Get("stringify"))
	s.parseJSON, _ = goja.AssertFunction(rt.Get("JSON").ToObject(rt).Get("parse"))
	s.objectProto = rt.Get("Object").ToObject(rt).Get("prototype").ToObject(rt)
	s.defineState()
	s.harden()

	// Register packs.
	for _, p := range packs {
		for _, f := range p.Funcs {
			s.Func(f)
		}
		if p.Install != nil {
			p.Install(s)
		}
		for name, help := range p.HelpEntries {
			s.helpEntries[name] = help
		}
		s.packs = append(s.packs, p)
	}

	// Snapshot the globalThis keys that exist after registration so
	// Execute() can roll back any user-added keys afterwards.
	s.baseKeys = snapshotGlobalKeys(rt)

	return s
}

// SetExecTimeout overrides the default 120s per-Execute wall-clock
// cap. The cap does not run while a script waits on a person; see
// WhileWaiting. Useful for tests (smaller) and for trusted operator scripts
// (larger). Zero disables the timeout entirely — fine for fakes.
func (s *Sandbox) SetExecTimeout(d time.Duration) {
	s.execTimeout = d
}

// WhileWaiting runs fn — a call that blocks on a person, such as an
// InputRequester — with the execution timeout paused, then re-arms it with
// the time that was left. A human's answer is not script time: charging it
// to the budget made a slow approver see "execution timeout exceeded"
// instead of their own reply. The budget is paused, not extended, so a script
// that burns CPU after the wait is still cut off at the remaining time.
//
// Cancelling the context of ExecuteTurnContext still interrupts the script
// immediately: that watcher is independent of this timer. fn must therefore
// be a call that returns when its caller gives up; WhileWaiting only stops
// the clock. Call it from the goroutine running the script, as pack handlers
// do. Outside an execution, or with no timeout, it just calls fn.
func (s *Sandbox) WhileWaiting(fn func() error) error {
	c := s.clock
	if c == nil || !c.pause() {
		return fn()
	}
	defer c.resume()
	return fn()
}

// Request is requester.Request with the execution timeout paused for its
// duration; see WhileWaiting. Packs use it for every prompt to a person.
func (s *Sandbox) Request(requester InputRequester, req InputRequestData) (value any, err error) {
	_ = s.WhileWaiting(func() error {
		value, err = requester.Request(req)
		return nil
	})
	return value, err
}

// SetMaxLogBytes overrides DefaultMaxLogBytes, the cap on one turn's
// log() output. Zero restores the default; negative removes the cap.
//
// Lower it for a model with a small context window: a turn's logs are
// replayed in every subsequent prompt of the session, so this is one of
// the few per-turn costs that compounds.
func (s *Sandbox) SetMaxLogBytes(n int) {
	s.maxLogBytes = n
}

// SetMaxStateBytes overrides DefaultMaxStateBytes, the cap on the JSON a
// turn may leave in `state`. Zero restores the default; negative removes
// the cap.
//
// State never enters the prompt (only logs and a digest do), so this is a
// memory and persistence bound, not a context one: size it by what the host
// can afford to hold and store per session, not by the model's window.
func (s *Sandbox) SetMaxStateBytes(n int) {
	s.maxStateBytes = n
}

// snapshotGlobalKeys returns the set of enumerable keys currently on
// globalThis. Non-enumerable built-ins (Object, Array, console, ...)
// aren't in the enumerable set and never need to be reset.
func snapshotGlobalKeys(rt *goja.Runtime) map[string]struct{} {
	keys := rt.GlobalObject().Keys()
	set := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		set[k] = struct{}{}
	}
	return set
}

// resetGlobals deletes any globalThis key that wasn't present after
// pack registration. Called before each Execute so a previous run's
// `globalThis.foo = ...` doesn't leak into the next one.
func (s *Sandbox) resetGlobals() {
	if len(s.baseKeys) == 0 {
		return
	}
	global := s.runtime.GlobalObject()
	for _, k := range global.Keys() {
		if _, kept := s.baseKeys[k]; !kept {
			_ = global.Delete(k)
		}
	}
}

// registerCorePrimitives installs the always-on primitives: log,
// print, console, text, plan, step, parseUrl.
func (s *Sandbox) registerCorePrimitives() {
	rt := s.runtime

	// log / print / console — every argument is JSON-stringified
	// unless it's a string (in which case it passes through).
	logFn := func(call goja.FunctionCall) goja.Value {
		s.emitConsole("", argStrings(call.Arguments)...)
		return goja.Undefined()
	}
	_ = rt.Set("log", logFn)
	_ = rt.Set("print", logFn)
	_ = rt.Set("console", s.buildConsole(rt, logFn))

	// text — multiline string builder.
	_ = rt.Set("text", func(call goja.FunctionCall) goja.Value {
		var lines []string
		for _, arg := range call.Arguments {
			lines = append(lines, arg.String())
		}
		return rt.ToValue(strings.Join(lines, "\n"))
	})

	// assert(cond, message?) — fail the run LOUDLY when an invariant is
	// violated, instead of computing on bad data. A failed assertion throws,
	// surfacing to the model as an error event next turn (the same channel a
	// failed sql.query uses), so it self-corrects rather than silently
	// producing a wrong answer. This is the one dev affordance the loop lacked:
	// a way for the model to turn its own logic errors into recoverable signals.
	_ = rt.Set("assert", func(call goja.FunctionCall) goja.Value {
		if call.Argument(0).ToBoolean() {
			return goja.Undefined()
		}
		msg := "assertion failed"
		if len(call.Arguments) > 1 {
			if m := strings.TrimSpace(call.Argument(1).String()); m != "" {
				msg = "assertion failed: " + m
			}
		}
		panic(rt.NewGoError(fmt.Errorf("%s", msg)))
	})

	// answer — deliver the run's final result and end it. Accepts a
	// string (rendered as the answer) or any JSON value (stringified).
	// The loop reads this after Execute and terminates, so the model
	// finishes from inside its script rather than emitting a DONE marker.
	// Calling it more than once keeps the last value.
	_ = rt.Set("answer", func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) == 0 {
			return goja.Undefined()
		}
		out := formatValue(call.Argument(0))
		s.answered = true
		s.answerText = out
		s.Emit(Event{Kind: EventAnswer, Summary: "answer", Result: out})
		return goja.Undefined()
	})

	// parseUrl(url) — Go-backed URL parser. Browser URL API is
	// unavailable in Goja; this is the replacement. Uses
	// ParseRequestURI so relative URLs are rejected.
	_ = rt.Set("parseUrl", func(call goja.FunctionCall) goja.Value {
		rawURL := call.Argument(0).String()
		if rawURL == "" {
			return goja.Null()
		}
		parsed, err := url.ParseRequestURI(rawURL)
		if err != nil || parsed.Host == "" {
			return goja.Null()
		}
		return rt.ToValue(map[string]any{
			"href":     parsed.String(),
			"protocol": parsed.Scheme + ":",
			"hostname": parsed.Hostname(),
			"port":     parsed.Port(),
			"pathname": parsed.Path,
			"search":   parsed.RawQuery,
			"hash":     parsed.Fragment,
		})
	})

	// Core help entries.
	s.helpEntries["log"] = "log(...args) — Output to console. Objects are JSON-serialized."
	s.helpEntries["assert"] = "assert(cond, message?) — throw if cond is falsy; the message surfaces as an error next turn so you can self-correct. Guard inputs/results instead of computing on bad data."
	s.helpEntries["console"] = "console.{log,info,debug,warn,error,dir,trace,assert,table,count,countReset,time,timeEnd,group,groupEnd} — standard debugging console; output is visible next turn. console.table(rows) prints objects as a text table; console.assert logs (does not throw)."
	s.helpEntries["text"] = "text(...lines) — Join arguments with newlines. Useful for building multiline strings."
	s.helpEntries["parseUrl"] = "parseUrl(url) — Parse an absolute URL string. Returns {href, protocol, hostname, port, pathname, search, hash} or null for relative URLs/invalid input."
}

// answerDecl and userOutputDecl are the two ways a run finishes, and
// defaultCorePrompt declares exactly one: the one this sandbox's loop
// honours. labs/codeloop measured what naming a finish the run did not
// wire costs — a model that tries to finish, is told the function does
// not exist or is ignored, and retries until the turn cap: +8 passes in
// 60 once the declarations matched, and turn-cap failures from 30% of
// runs to 7%.
const answerDecl = `/** End the task and give result (markdown or JSON) to the user. */
declare function answer(result: string | object): void;
`

const userOutputDecl = `/** Write for the user: the task's result. log/console are for you; print is what the user reads. */
declare function print(...values: any[]): void;
/** END the task once this script returns; message is added after what you printed. Call it only when the work is done. This is how you finish. */
declare function exit(message?: string): void;
`

// defaultCorePrompt declares what a script needs to work at all: the
// finish ({{finish}}), log, and state. The other core globals (console,
// assert, text, parseUrl, help) stay registered — a model reaches for
// console.log by habit — but naming them would only lengthen the prompt;
// help() lists them.
const defaultCorePrompt = `{{finish}}/** Show values to yourself; you read them before writing the next script. */
declare function log(...values: any[]): void;
/** Saved with JSON.stringify for your next script; add fields, it cannot be replaced. You see its shape, not its values. */
declare const state: Record<string, any>;`

// SetCorePrompt replaces the core declarations in SystemPrompt, for an
// agent that documents fewer of the always-registered globals. The
// globals themselves stay registered. Empty restores the default.
func (s *Sandbox) SetCorePrompt(prompt string) {
	s.corePrompt = prompt
}

// SystemPrompt builds the primitives documentation from all registered
// packs. Appended to the agent loop's base instructions so the LLM
// knows what's available. Pack prompts use TypeScript .d.ts format
// wrapped in a single code fence; the "context" pack (dynamic
// session data) is appended as prose after the fence.
func (s *Sandbox) SystemPrompt() string {
	core := s.corePrompt
	if core == "" {
		finish := answerDecl
		if s.userOutput {
			finish = userOutputDecl
		}
		core = strings.Replace(defaultCorePrompt, "{{finish}}", finish, 1)
	}
	dts := []string{core}

	var prose []string
	for _, p := range s.packs {
		if p.Prompt == "" {
			continue
		}
		if p.Name == "context" {
			prose = append(prose, p.Prompt)
		} else {
			dts = append(dts, p.Prompt)
		}
	}

	var out strings.Builder
	out.WriteString("```typescript\n")
	out.WriteString(strings.Join(dts, "\n\n"))
	out.WriteString("\n```")

	if len(prose) > 0 {
		out.WriteString("\n\n")
		out.WriteString(strings.Join(prose, "\n\n"))
	}

	return out.String()
}

// SetOnEvent registers a callback that receives every sandbox event.
// Nil clears the callback. The loop uses this to relay events into
// its public RunEvent stream.
func (s *Sandbox) SetOnEvent(fn OnEvent) {
	s.onEvent = fn
}

// Emit sends an event to the callback if one is registered, and
// records the script's effects for TurnEffects.
func (s *Sandbox) Emit(evt Event) {
	if evt.Kind == EventFileWrite || evt.Kind == EventExec {
		s.turnEffects = append(s.turnEffects, evt.Summary)
	}
	if s.onEvent != nil {
		s.onEvent(evt)
	}
}

// Packs returns the registered pack list (for inspection / debugging).
func (s *Sandbox) Packs() []Pack {
	return s.packs
}

// TakeAnswer reports the value passed to answer() during the most recent
// Execute and whether answer() was called. The loop uses it as a terminal
// signal: a called answer() ends the run with this value as the final
// response. State is reset at the start of each Execute.
func (s *Sandbox) TakeAnswer() (value string, ok bool) {
	return s.answerText, s.answered
}

// Execute runs JavaScript in the sandbox and returns the auto-return
// value (the last expression). Code is wrapped in an IIFE so each
// call gets its own scope. Logs from this call are surfaced as the
// return value when the script didn't produce one.
//
// Panics from host pack handlers are recovered into a sandbox error
// so a malformed exposure doesn't crash the agent goroutine.
func (s *Sandbox) Execute(code string) (result string, err error) {
	s.logs = nil
	s.turnEffects = nil
	s.answered = false
	s.answerText = ""
	s.calls, s.execCtx = 0, context.Background()
	s.beginRun()
	defer s.endRun()
	s.resetGlobals()
	defer s.installDeterminism()()
	s.Emit(Event{Kind: EventScript, Summary: "execute", Detail: code})
	if code, err = ExpandRawText(code); err != nil {
		s.Emit(Event{Kind: EventError, Summary: "script error", Detail: err.Error()})
		return "", err
	}

	defer func() {
		if r := recover(); r != nil {
			s.runtime.ClearInterrupt()
			s.Emit(Event{Kind: EventError, Summary: "pack panic", Detail: fmt.Sprintf("%v", r)})
			err = fmt.Errorf("sandbox: recovered from pack panic: %v", r)
		}
	}()

	if s.execTimeout > 0 {
		s.clock = startExecClock(s.runtime, s.execTimeout)
		defer func() {
			s.clock.stop()
			s.clock = nil
		}()
	}

	s.site = autoReturnFix(code)
	wrapped := wrapIIFE(code)
	val, err := s.runtime.RunString(wrapped)
	if herr := s.settleHalt(); herr != nil {
		if s.fatal != nil {
			s.Emit(Event{Kind: EventError, Summary: "script error", Detail: herr.Error()})
		}
		return "", herr
	}
	if err != nil {
		s.runtime.ClearInterrupt()
		s.Emit(Event{Kind: EventError, Summary: "script error", Detail: err.Error()})
		return "", err
	}

	if val == nil || goja.IsUndefined(val) || goja.IsNull(val) {
		if len(s.logs) > 0 {
			var lines []string
			for _, l := range s.logs {
				lines = append(lines, l.Message)
			}
			output := strings.Join(lines, "\n")
			s.Emit(Event{Kind: EventScriptResult, Summary: "result", Result: output})
			return output, nil
		}
		s.Emit(Event{Kind: EventScriptResult, Summary: "result", Result: ""})
		return "", nil
	}

	output := formatValue(val)
	const maxOutputLen = 4000
	if len(output) > maxOutputLen {
		output = output[:maxOutputLen] + "\n... (truncated, " + fmt.Sprintf("%d", len(output)) + " chars total)"
	}
	s.Emit(Event{Kind: EventScriptResult, Summary: "result", Result: output})
	return output, nil
}

// SetBlocks sets the raw text blocks the next ExecuteTurn exposes to the
// script as the global array `blocks`.
func (s *Sandbox) SetBlocks(blocks []string) {
	s.blocks = blocks
}

func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// ExecuteTurn runs one script. stateJSON (what the previous script left in
// state) is injected as the global `state`; whatever state holds when the
// script ends is marshalled to JSON and returned as ret for the loop to
// thread into the next turn — it is NOT serialised into the LLM-visible
// result. logs holds the joined log() output, which (plus a structural
// digest the loop derives from ret) is the only thing the model sees back.
// A script that throws returns nil ret, so the loop keeps the previous
// state.
//
// ExecuteTurn cannot be cancelled except by the exec timeout; use
// ExecuteTurnContext when the caller has a context.
func (s *Sandbox) ExecuteTurn(code string, stateJSON json.RawMessage) (logs string, ret json.RawMessage, err error) {
	return s.ExecuteTurnContext(context.Background(), code, stateJSON)
}

// ExecuteTurnContext is ExecuteTurn that also stops when ctx ends: the
// runtime is interrupted, so a CPU-bound script (`while(true){}`) does not
// outlive a client that went away or a server shutting down, which the exec
// timeout alone would let run for up to two minutes.
//
// When ctx ends the turn, err is ctx.Err() itself (context.Canceled or
// DeadlineExceeded), not a script error, so a caller can tell "stop" from
// "the script is wrong". ret is nil, so the previous state is kept. The
// interrupt is cleared before returning, so a pooled sandbox runs the next
// turn normally.
func (s *Sandbox) ExecuteTurnContext(ctx context.Context, code string, stateJSON json.RawMessage) (logs string, ret json.RawMessage, err error) {
	if cerr := ctx.Err(); cerr != nil {
		return "", nil, cerr
	}
	s.logs = nil
	s.turnEffects = nil
	s.answered = false
	s.doneCalled, s.doneMessage = false, ""
	s.answerText = ""
	s.calls, s.execCtx = 0, ctx
	s.beginRun()
	defer s.endRun()
	s.resetGlobals()
	defer s.installDeterminism()()
	s.Emit(Event{Kind: EventScript, Summary: "execute", Detail: code})

	defer func() {
		if r := recover(); r != nil {
			s.runtime.ClearInterrupt()
			s.Emit(Event{Kind: EventError, Summary: "pack panic", Detail: fmt.Sprintf("%v", r)})
			err = fmt.Errorf("sandbox: recovered from pack panic: %v", r)
		}
	}()

	if s.execTimeout > 0 {
		s.clock = startExecClock(s.runtime, s.execTimeout)
		defer func() {
			s.clock.stop()
			s.clock = nil
		}()
	}

	// The watcher is joined before returning: a goroutine left behind
	// would call Interrupt on a runtime the next (pooled) turn is already
	// using, killing a script that was never cancelled.
	var ctxInterrupted atomic.Bool
	stopWatch, watchDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			ctxInterrupted.Store(true)
			s.runtime.Interrupt(ctx.Err())
		case <-stopWatch:
		}
	}()
	defer func() {
		close(stopWatch)
		<-watchDone
		if ctxInterrupted.Load() {
			s.runtime.ClearInterrupt()
			// Even a script that caught nothing and returned normally
			// belongs to a turn the caller has abandoned.
			if err == nil || errors.As(err, new(*goja.InterruptedError)) {
				logs, ret, err = s.joinedLogs(), nil, ctx.Err()
			}
		}
	}()

	// Hand the previous state to the accessor defined in New; an
	// empty/invalid blob yields {}. Reset afterwards so a pooled sandbox
	// does not hold the last script's data until the next turn.
	s.notices = nil
	s.stateVal = s.hydrateState(stateJSON)
	defer func() { s.stateVal = s.runtime.NewObject() }()

	if code, err = ExpandRawText(code); err != nil {
		s.Emit(Event{Kind: EventError, Summary: "script error", Detail: err.Error()})
		return "", nil, err
	}

	// A `state` of the script's own would hide the carried one, and the
	// turn would then keep nothing, silently; see declaresState.
	if declaresState(code) {
		err = errors.New(stateShadowedMsg)
		s.Emit(Event{Kind: EventError, Summary: "script error", Detail: err.Error()})
		return "", nil, err
	}

	// Inject `blocks`, the reply's other fenced blocks, as a real array.
	if encoded, mErr := json.Marshal(nonNilStrings(s.blocks)); mErr == nil {
		if escaped, eErr := json.Marshal(string(encoded)); eErr == nil {
			_, _ = s.runtime.RunString("blocks = JSON.parse(" + string(escaped) + ");")
		}
	}

	// The script runs in a closure of its own, so a top-level const may be
	// declared again next turn. state itself cannot be replaced (its setter
	// throws), so what the script changed inside it is what carries.
	s.site = siteBase{lines: countLines(code)}
	_, runErr := s.runtime.RunString("(function(){\n" + code + "\n})()")
	// A halt is decided by what the sandbox recorded, never by the interrupt
	// value: the exec timeout or the context may have interrupted after it,
	// and the context wins (the stored script simply re-runs later).
	if s.halted() && !ctxInterrupted.Load() {
		herr := s.settleHalt()
		if s.fatal != nil {
			s.Emit(Event{Kind: EventError, Summary: "script error", Detail: herr.Error()})
		}
		return s.joinedLogs(), nil, herr
	}
	if runErr != nil {
		s.runtime.ClearInterrupt()
		if ctxInterrupted.Load() {
			// Not a script error: do not emit one, and let the deferred
			// join above turn this into ctx.Err().
			return s.joinedLogs(), nil, runErr
		}
		s.Emit(Event{Kind: EventError, Summary: "script error", Detail: runErr.Error()})
		return s.joinedLogs(), nil, runErr
	}

	logs = s.joinedLogs()
	ret, err = s.saveState()
	if err != nil {
		s.runtime.ClearInterrupt()
		s.Emit(Event{Kind: EventError, Summary: "script error", Detail: err.Error()})
		return logs, nil, err
	}
	s.Emit(Event{Kind: EventScriptResult, Summary: "result", Result: logs})
	return logs, ret, nil
}

// saveState serialises state with the runtime's JSON.stringify, so it
// keeps exactly what a script's author expects "saved as JSON" to keep:
// NaN and Infinity become null, functions and undefined drop out, a Date
// becomes its ISO string, toJSON is honoured. Go's encoder refused the
// first three outright, and the refusal surfaced as no state at all — one
// NaN from Number("n/a") emptied state for every later script, silently.
//
// What JSON.stringify throws on (a cycle, a BigInt) is the script's error,
// as it would be in any JS program; the caller keeps the previous state.
func (s *Sandbox) saveState() (json.RawMessage, error) {
	val := s.stateVal
	if val == nil || goja.IsUndefined(val) || goja.IsNull(val) || s.stringify == nil {
		return nil, nil
	}
	out, err := s.stringify(goja.Undefined(), val)
	if err != nil {
		return nil, fmt.Errorf("state could not be saved: %s", strings.TrimPrefix(err.Error(), "TypeError: "))
	}
	if goja.IsUndefined(out) || out.String() == "null" {
		return nil, nil
	}
	encoded := out.String()
	s.noticeUnsavable(val)
	limit := s.maxStateBytes
	if limit == 0 {
		limit = DefaultMaxStateBytes
	}
	// The loop holds this in memory and persists it every turn, and a script
	// can grow it without bound; refusing here keeps the previous state and
	// tells the model what to do, which is cheaper than an OOM.
	if limit > 0 && len(encoded) > limit {
		return nil, fmt.Errorf("state is %d bytes, over the %d byte limit; keep less in state "+
			"(aggregate, or drop raw rows once you have derived what you need) and run again",
			len(encoded), limit)
	}
	return json.RawMessage(encoded), nil
}

// TakeNotices returns, and clears, the remarks the last turn left for the
// model: things that did not fail the script but that it would otherwise
// find out only a turn later, from a state that is missing something.
func (s *Sandbox) TakeNotices() []string {
	n := s.notices
	s.notices = nil
	return n
}

// DefaultMaxStateBytes caps the JSON a turn may leave in `state` when
// Sandbox.SetMaxStateBytes has not changed it.
const DefaultMaxStateBytes = 4 << 20

// DefaultMaxLogBytes caps one turn's log() output when
// Sandbox.SetMaxLogBytes has not lowered it.
//
// A turn's logs are the model's only visible channel out of the
// sandbox, and they are replayed in every later prompt of the session —
// so one script that logs a whole dataset instead of returning it does
// not cost one turn, it costs every turn after it. The system prompt
// asks the model not to do that; this is what happens when it does
// anyway.
const DefaultMaxLogBytes = 16 * 1024

// joinedLogs returns the captured log lines joined by newlines, bounded
// by the configured cap.
func (s *Sandbox) joinedLogs() string {
	if len(s.logs) == 0 {
		return ""
	}
	lines := make([]string, 0, len(s.logs))
	for _, l := range s.logs {
		lines = append(lines, l.Message)
	}
	return truncateLogs(strings.Join(lines, "\n"), s.maxLogBytes)
}

// truncateLogs bounds log output to max bytes, keeping the head and the
// tail. Both, because the two halves carry different things: the head
// has how the script proceeded, and the tail typically has what it
// concluded — a total, a count, the line the agent actually meant to
// read. Head-only truncation reliably drops the one line that mattered.
func truncateLogs(out string, max int) string {
	if max == 0 {
		max = DefaultMaxLogBytes
	}
	if max < 0 || len(out) <= max {
		return out
	}
	head := max * 3 / 4
	tail := max - head
	// Cut on rune boundaries: a byte cut inside a multi-byte character (an umlaut in German
	// text) hands the model invalid UTF-8.
	h := head
	for h > 0 && !utf8.RuneStart(out[h]) {
		h--
	}
	t := len(out) - tail
	for t < len(out) && !utf8.RuneStart(out[t]) {
		t++
	}
	return out[:h] +
		fmt.Sprintf("\n... (%d bytes of log output omitted — log selectively, or return data instead) ...\n", t-h) +
		out[t:]
}

// formatValue converts a Goja value to the string the LLM sees back
// as the execution result.
func formatValue(val goja.Value) string {
	exported := val.Export()
	if exported == nil {
		return ""
	}
	if s, ok := exported.(string); ok {
		return s
	}
	if _, ok := exported.(float64); ok {
		return fmt.Sprintf("%v", exported)
	}
	if _, ok := exported.(int64); ok {
		return fmt.Sprintf("%v", exported)
	}
	if _, ok := exported.(bool); ok {
		return fmt.Sprintf("%v", exported)
	}
	b, err := json.Marshal(exported)
	if err != nil {
		return fmt.Sprintf("%v", exported)
	}
	return string(b)
}

// wrapIIFE wraps user code in an immediately-invoked function
// expression so each Execute call has its own scope. Auto-returns
// the last expression (REPL-style).
func wrapIIFE(code string) string {
	return "(function(){\n" + autoReturn(code) + "\n})()"
}

// autoReturn prepends "return" to the last expression statement so
// the IIFE returns its value. Statements that can't be returned
// (var/let/const, control flow, function/class declarations) pass
// through.
//
// Only a line that begins at the top level is a candidate. One that
// begins inside a bracket, string, template literal or block comment
// opened on an earlier line is the tail of a longer statement, and
// prefixing it injects `return` into the middle of that statement:
// `f(1,\n2)` would become `f(1,\nreturn 2)`, and a line of a multi-line
// template would silently change the text the callee receives. In that
// case the code is left alone and the value is lost, never the program.
func autoReturn(code string) string {
	lines := strings.Split(code, "\n")
	topLevel := topLevelLineStarts(code)
	for i := len(lines) - 1; i >= 0; i-- {
		if !topLevel[i] {
			break
		}
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" || strings.HasPrefix(trimmed, "//") {
			continue
		}
		if isStatement(trimmed) {
			break
		}
		lines[i] = "return " + strings.TrimSpace(lines[i])
		break
	}
	return strings.Join(lines, "\n")
}

// topLevelLineStarts reports, for each line of code as strings.Split
// would cut it, whether the line begins at bracket depth zero and
// outside any string, template literal or block comment.
//
// It is a scanner, not a parser, and errs towards false. Regular
// expression literals are not recognised (telling `/` from division
// needs the grammar), so a bracket or quote inside one can skew what
// follows; the caller then declines to auto-return, or isStatement
// still vets the line. `${...}` inside a template is scanned as code,
// so a template nested in a substitution is tracked correctly.
func topLevelLineStarts(code string) []bool {
	const (
		inCode = iota
		inSingle
		inDouble
		inTemplate
		inLineComment
		inBlockComment
	)
	starts := []bool{true}
	state, depth := inCode, 0
	// The bracket depth at which each open `${` began, innermost last:
	// the `}` that brings depth back there resumes the template.
	var subst []int

	for i := 0; i < len(code); i++ {
		c := code[i]
		if c == '\n' {
			switch state {
			case inLineComment:
				state = inCode
			case inSingle, inDouble:
				// A plain quote cannot span lines; a backslash before
				// the newline (a continuation) skipped it below.
				state = inCode
			}
			starts = append(starts, state == inCode && depth == 0 && len(subst) == 0)
			continue
		}
		switch state {
		case inSingle, inDouble, inTemplate:
			quote := byte('`')
			switch state {
			case inSingle:
				quote = '\''
			case inDouble:
				quote = '"'
			}
			switch {
			case c == '\\' && i+1 < len(code):
				i++
				if code[i] == '\n' {
					// Continuation: still inside the literal.
					starts = append(starts, false)
				}
			case c == quote:
				state = inCode
			case state == inTemplate && c == '$' && i+1 < len(code) && code[i+1] == '{':
				i++
				subst = append(subst, depth)
				state = inCode
			}
		case inLineComment:
		case inBlockComment:
			if c == '*' && i+1 < len(code) && code[i+1] == '/' {
				i++
				state = inCode
			}
		case inCode:
			switch c {
			case '\'':
				state = inSingle
			case '"':
				state = inDouble
			case '`':
				state = inTemplate
			case '/':
				if i+1 < len(code) && code[i+1] == '/' {
					state = inLineComment
				} else if i+1 < len(code) && code[i+1] == '*' {
					i++
					state = inBlockComment
				}
			case '(', '[', '{':
				depth++
			case '}':
				if n := len(subst); n > 0 && depth == subst[n-1] {
					subst = subst[:n-1]
					state = inTemplate
				} else if depth > 0 {
					depth--
				}
			case ')', ']':
				if depth > 0 {
					depth--
				}
			}
		}
	}
	return starts
}

// isStatement reports whether the trimmed line is a statement that
// can't be auto-returned. Conservative on purpose — when in doubt
// don't prepend `return`, because invalid JS aborts the whole run.
func isStatement(line string) bool {
	// Multi-statement line (a semicolon that isn't the trailing one) —
	// too risky to auto-return.
	stripped := strings.TrimRight(line, "; \t")
	if hasTopLevelSemicolon(stripped) {
		return true
	}

	prefixes := []string{
		"return ", "return;",
		"var ", "let ", "const ",
		"if ", "if(",
		"for ", "for(",
		"while ", "while(",
		"do ", "do{",
		"switch ", "switch(",
		"try ", "try{",
		"function ", "class ",
		"throw ", "break", "continue",
		// Continuations of a block that opened on an earlier line. A
		// closing brace in front of them (`} else {`) is caught below,
		// but they also appear at the start of a line, and the
		// semicolon check no longer covers them now that it ignores
		// semicolons nested in braces.
		"else ", "else{", "finally ", "finally{",
		"case ", "default:",
	}
	for _, p := range prefixes {
		if strings.HasPrefix(line, p) {
			return true
		}
	}

	// Closing brackets are continuations of multi-line expressions.
	// `]);` closes `plan([...])`; `});` closes `foo({...})`. We can't
	// auto-return one of these — it'd produce invalid JS.
	if len(line) > 0 && (line[0] == '}' || line[0] == ')' || line[0] == ']') {
		return true
	}
	return false
}

// hasTopLevelSemicolon reports whether line holds a semicolon that
// actually separates two statements, as opposed to one nested inside
// brackets (a function body, a `for` header, an object literal), inside
// a string or template literal, or inside a comment.
//
// The distinction is what lets isStatement tell one expression from two
// statements. `marks.map(function (m) { return m.id; })` is a single
// expression whose value is worth returning; a plain search for ";"
// reads it as two statements and silently drops the result.
//
// Two things are deliberately not tracked. Regular-expression literals
// need the parser's context to tell `/` from division, and a regex
// holding a semicolon is rare. `${...}` inside a template literal is
// treated as part of the string rather than as code. Both fall back to
// reporting a statement, which is the conservative answer: the caller
// then declines to auto-return, costing a return value rather than
// producing invalid JS.
func hasTopLevelSemicolon(line string) bool {
	depth := 0
	for i := 0; i < len(line); i++ {
		switch c := line[i]; c {
		case '\'', '"', '`':
			end := endOfString(line, i)
			if end < 0 {
				// Unterminated: the expression continues on another
				// line and this one can't be returned on its own.
				return true
			}
			i = end

		case '/':
			if i+1 >= len(line) {
				continue
			}
			switch line[i+1] {
			case '/':
				// Line comment — nothing after it is code.
				return false
			case '*':
				end := strings.Index(line[i+2:], "*/")
				if end < 0 {
					return true
				}
				i += 2 + end + 1
			}

		case '(', '[', '{':
			depth++

		case ')', ']', '}':
			// Floor at zero: a line may close a bracket it never
			// opened, and a negative depth would misread every
			// semicolon after it.
			if depth > 0 {
				depth--
			}

		case ';':
			if depth == 0 {
				return true
			}
		}
	}
	return false
}

// endOfString returns the index of the quote that closes the string
// literal opening at start, or -1 if the line ends first. Escapes are
// honoured, so "a\";b" is one string and not a statement break.
func endOfString(line string, start int) int {
	quote := line[start]
	for i := start + 1; i < len(line); i++ {
		switch line[i] {
		case '\\':
			i++
		case quote:
			return i
		}
	}
	return -1
}

// Logs returns the captured log entries from the last Execute call.
func (s *Sandbox) Logs() []LogEntry {
	return s.logs
}

// Runtime exposes the underlying Goja runtime. Used by packs that
// need to call rt methods directly (the markdown / require packs are
// the primary callers).
func (s *Sandbox) Runtime() *goja.Runtime {
	return s.runtime
}

// AddSkillCode registers a JS module body that the require(name)
// primitive can load. Packs that ship companion JS modules call
// this from their Install function.
func (s *Sandbox) AddSkillCode(name, code string) {
	s.skillCode[name] = code
}

// SkillCode returns the JS body registered under name, or "" when
// no such skill is registered. Used by the require pack.
func (s *Sandbox) SkillCode(name string) (string, bool) {
	code, ok := s.skillCode[name]
	return code, ok
}

// RequireCacheGet returns a previously-cached require() result, or
// nil when none. Used by the require pack to avoid re-running a
// module body within a single session.
func (s *Sandbox) RequireCacheGet(name string) (goja.Value, bool) {
	v, ok := s.requireCache[name]
	return v, ok
}

// RequireCacheSet caches a require() result for the rest of the
// session. The require pack calls this after a successful first
// load; subsequent require(name) calls return the cached value.
func (s *Sandbox) RequireCacheSet(name string, v goja.Value) {
	s.requireCache[name] = v
}

// AddHelpEntry registers a help entry. Pack Install functions can
// call this to grow the help() listing after registration without
// having to mutate the Pack struct.
func (s *Sandbox) AddHelpEntry(name, description string) {
	s.helpEntries[name] = description
}

// HelpEntry returns the help text registered under name and a
// found-flag. Used by the help pack to format help() output and by
// the skill discovery pack to format skillGet().
func (s *Sandbox) HelpEntry(name string) (string, bool) {
	v, ok := s.helpEntries[name]
	return v, ok
}

// HelpEntries returns a sorted slice of (name, description) pairs
// suitable for rendering the help() overview. The map is internal;
// the slice is a copy callers can iterate safely.
func (s *Sandbox) HelpEntries() []HelpEntry {
	names := make([]string, 0, len(s.helpEntries))
	for name := range s.helpEntries {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]HelpEntry, len(names))
	for i, name := range names {
		out[i] = HelpEntry{Name: name, Description: s.helpEntries[name]}
	}
	return out
}

// HelpEntry is one (name, description) pair returned by HelpEntries.
type HelpEntry struct {
	Name        string
	Description string
}
