package agentloop

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
)

// Phase is the half of a turn a Step ran: the model writing a script, or the
// sandbox running it.
type Phase int

const (
	PhaseThink Phase = iota + 1
	PhaseAct
)

// Outcome says what the caller does next.
type Outcome int

const (
	// OutcomeContinue: the run is open; call Step again.
	OutcomeContinue Outcome = iota
	// OutcomeAnswered: the run ended with a response.
	OutcomeAnswered
	// OutcomeFailed: the run ended without one. See Step for what err means
	// next to it.
	OutcomeFailed
	// OutcomeSuspended (declared in suspend.go): the run is open and waiting;
	// continue it with StepRequest.Resume.
)

// ErrNoOpenRun is returned by Step, called without a Message, when the
// session's latest run already ended (or the session has no run at all).
var ErrNoOpenRun = errors.New("agentloop: no open run to continue")

// StepRequest is the input to Loop.Step.
type StepRequest struct {
	SessionID string
	UserID    string
	Scope     Scope

	// Message starts a new run: the user step is appended under a fresh
	// RunID and the first Think follows. Empty continues the session's open
	// run instead, whatever phase its steps say is next.
	Message string

	// Script, with a Message, starts a program run: the host supplies the
	// run's first script and the model is never asked, in this Step or any
	// later one on the run. The Message is still the run's user step, so it
	// is what the run was started with and counts as human text. The run
	// ends with a response (what the script passed to answer(), or empty) or
	// an error; it never writes a result step, so no crash can leave it open
	// with nothing to run. A script that waits suspends and resumes exactly
	// as an agent's does. Without a Message it is an error.
	Script string

	// Resume ends the suspension an open run is waiting on, and the same
	// Step runs the script again from the top. It is exclusive with Message:
	// a Message starts a new run, which abandons a suspended one. A Resume
	// that matches no waiting call is ErrNotSuspended.
	Resume *Resume

	// Context is folded into the system prompt like RunRequest.Context. It
	// is not stored, so the caller repeats it on every Step.
	Context string

	// InitialState is laid over the session's state when a run starts, as
	// RunRequest.InitialState does, and is ignored without a Message.
	InitialState json.RawMessage

	OnEvent func(RunEvent)
}

// StepResult is what one phase did.
type StepResult struct {
	// RunID is the run this Step belongs to, set even when err is non-nil
	// once the run exists.
	RunID   string
	Phase   Phase
	Outcome Outcome

	// Status is "completed", "error" or "max_iterations" once the run has
	// ended, "suspended" while it waits on a Resume, empty while it
	// continues.
	Status string

	// Steps are the steps this call appended, with Seq filled in.
	Steps []RunStep

	// Suspend is what the run waits for, when Outcome is OutcomeSuspended
	// (Status "suspended"). The same value comes back from every Step on the
	// run until a Resume answers it.
	Suspend *sandbox.Suspension

	// State is the session's state after an Act.
	State json.RawMessage

	// Usage is the token spend of this call: its model call, plus the
	// compaction it triggered.
	Usage CallTokens

	DataBytesCarried int64
	FinalText        string
	AnswerWarnings   []string
	SystemPrompt     string

	// cut marks an Act abandoned because the context ended mid-script, so
	// that the driver reports the context's error rather than a script's.
	cut bool
}

// Step runs exactly one phase of a run and returns.
//
// Which phase is next is read from the log, not from memory: a script
// written and not yet run is run, anything else asks the model for the next
// one. A Step after a crash therefore runs the script that was stored
// rather than asking for a new one. The cost is that Act is at-least-once:
// a crash after a script ran but before its result was stored runs it
// again, so scripts whose effects matter must tolerate that.
//
// The error contract is two-valued. A non-nil error with OutcomeFailed
// means the run ended: its terminal step was written, or the context ended
// (which writes nothing, leaving the run open for another Step). A non-nil
// error with OutcomeContinue is an infrastructure failure — the store, the
// sandbox builder — and retrying the same Step is safe because the phase is
// derived from the log; the one exception is a failure after the user step
// of a Message call was written, which StepResult.RunID reports, and which
// is retried with an empty Message.
//
// Step does not call SessionStore.Finalize or emit "done": those summarise
// a whole run, which only the caller driving the phases can see.
//
// The sandbox is built per call and cleaned up on return, because any
// worker may run any phase. An engine that wants reuse wraps its
// SandboxBuilder in a pool.
func (l *loop) Step(ctx context.Context, req StepRequest) (res StepResult, err error) {
	ctx, cancel := context.WithTimeoutCause(ctx, l.cfg.RunTimeout,
		fmt.Errorf("%w after %s — raise Config.RunTimeout for a slow host", ErrRunTimeout, l.cfg.RunTimeout))
	defer cancel()

	ctx, span := l.tracer.Start(ctx, spanStep, trace.WithAttributes(
		attribute.String(attrSessionID, req.SessionID),
	))
	defer func() {
		if err != nil {
			rerr := redactErr(l.cfg.Redactor, err)
			span.RecordError(rerr)
			span.SetStatus(codes.Error, rerr.Error())
		}
		span.SetAttributes(attribute.String(attrStatus, res.Status), attribute.Int(attrSteps, len(res.Steps)))
		span.End()
	}()

	if req.Script != "" && req.Message == "" {
		return StepResult{Outcome: OutcomeContinue}, errors.New("agentloop: StepRequest.Script starts a run and needs a Message: it is the run's user step")
	}
	if req.Resume != nil && req.Message != "" {
		return StepResult{Outcome: OutcomeContinue}, errors.New("agentloop: StepRequest.Resume and Message are exclusive: a Message starts a new run, a Resume continues the suspended one")
	}
	runReq := RunRequest{
		SessionID: req.SessionID, Scope: req.Scope, UserID: req.UserID,
		Message: req.Message, Context: req.Context, OnEvent: req.OnEvent,
	}
	if req.Message != "" {
		runReq.InitialState = req.InitialState
	}
	env, err := l.newEnv(ctx, runReq, true)
	if err != nil {
		return StepResult{Outcome: OutcomeContinue}, err
	}
	env.script = req.Script
	// finish fills what every exit reports, whatever phase got how far.
	var startUsage CallTokens
	finish := func(r StepResult, err error) (StepResult, error) {
		r.RunID = env.runID
		r.Steps = env.written
		r.SystemPrompt = env.sysPrompt
		r.DataBytesCarried = env.dataBytes
		r.AnswerWarnings = env.answerWarnings
		r.Usage.Prompt += startUsage.Prompt
		r.Usage.Completion += startUsage.Completion
		return r, err
	}
	defer l.closeTurn(env, nil)

	// One run's steps are at most the window of earlier history plus three
	// per iteration (script, result, a final response or error) plus the
	// user and summary steps, plus a suspend and a resume per iteration whose
	// script waited. Loading less could lose the run's own start.
	steps, err := l.loadSteps(ctx, req.SessionID, l.cfg.HistoryWindow+6*l.cfg.MaxIterations+4)
	if err != nil {
		return finish(StepResult{Outcome: OutcomeContinue}, fmt.Errorf("agentloop: load steps: %w", err))
	}

	if req.Message != "" {
		env.runID = newRunID()
		l.warnAbandoned(ctx, env, steps)
		cleanup, u, err := l.start(ctx, env, steps, req.Message)
		defer cleanup()
		startUsage = u
		if err != nil {
			return finish(StepResult{Outcome: OutcomeContinue}, err)
		}
	} else {
		prior, run, runID, ok := splitRun(steps)
		if !ok {
			if len(steps) > 0 && !hasUserStep(steps) {
				return finish(StepResult{Outcome: OutcomeContinue}, errors.New("agentloop: the open run's first step is not among the steps loaded; raise Config.MaxIterations or HistoryWindow consistently across workers"))
			}
			return finish(StepResult{Outcome: OutcomeContinue}, ErrNoOpenRun)
		}
		view := viewRun(run)
		if view.closed {
			env.runID = runID
			return finish(StepResult{Outcome: OutcomeContinue}, ErrNoOpenRun)
		}
		env.runID, env.run = runID, run
		// Checked before the sandbox is built: a run that is only waiting
		// costs a read of the log, which is what lets an engine poll it.
		if view.suspended != nil && req.Resume == nil {
			return finish(StepResult{Phase: PhaseAct, Outcome: OutcomeSuspended, Status: "suspended", Suspend: &view.suspended.Suspension}, ErrRunSuspended)
		}
		if req.Resume != nil {
			if err := checkResume(view, *req.Resume); err != nil {
				return finish(StepResult{Outcome: OutcomeContinue}, err)
			}
		}
		cleanup, u, err := l.resume(ctx, env, prior)
		defer cleanup()
		startUsage = u
		if err != nil {
			return finish(StepResult{Outcome: OutcomeContinue}, err)
		}
		if req.Resume != nil {
			if err := l.appendResume(ctx, env, view, *req.Resume); err != nil {
				return finish(StepResult{Outcome: OutcomeContinue}, err)
			}
		}
	}

	r, err := l.advance(ctx, env)
	return finish(r, err)
}

// maxLoadedSteps bounds how far loadSteps grows its window. A program that
// waits thousands of times is a bug, or a loop the host should have broken
// with a workflow of its own; past this the "first step is not among the
// steps loaded" error stands.
const maxLoadedSteps = 1 << 17

// loadSteps reads the latest n steps, and more when they do not reach the
// open run's start. The window is sized for an agent, which spends one
// iteration (at most six steps) per script, but a program is one iteration
// that can wait hundreds of times, two steps each; its own steps would push
// its user step out and every Step would fail. The window grows only when
// the newest steps are not led by their run's user step, so an agent, whose
// window always reaches it, pays for nothing.
func (l *loop) loadSteps(ctx context.Context, sessionID string, n int) ([]RunStep, error) {
	for {
		steps, err := l.cfg.Steps.LastN(ctx, sessionID, n)
		if err != nil || len(steps) < n || n >= maxLoadedSteps || runStartLoaded(steps) {
			return steps, err
		}
		n *= 4
	}
}

// runStartLoaded reports whether the newest steps include the user step of
// the run the last one belongs to. A run is whatever follows the last user
// step, so a window that cut the open run's start but kept an older run's
// would read that older run as the open one.
func runStartLoaded(steps []RunStep) bool {
	last := steps[len(steps)-1]
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].StepType == "user" {
			return steps[i].RunID == last.RunID || steps[i].RunID == "" || last.RunID == ""
		}
	}
	return last.RunID == ""
}

// runEnv is everything one run needs that is not in its steps. It holds
// nothing a restart could not rebuild: the prompt prefix and the state are
// derived from the store, the sandbox from the builder.
type runEnv struct {
	req       RunRequest
	sess      Session
	model     string
	sb        *sandbox.Sandbox
	sysPrompt string
	// fns are the sandbox's declared functions, read from its prompt the
	// first time a reply needs adapting.
	fns Functions

	// prior is the conversation before this run, as the model sees it.
	prior []llm.Message
	runID string
	// run is this run's steps. Run keeps it itself rather than re-reading
	// the store so that a store which fails to persist a step still leaves
	// the run able to finish, as it always could.
	run   []RunStep
	state json.RawMessage

	// strict turns a failed Append into an error. Run leaves it off: the
	// trace is best-effort there and a run is worth more than its log.
	strict bool

	// script is the host-supplied first script of a program run, written
	// by start; empty for an agent's run.
	script string

	written        []RunStep
	dataBytes      int64
	answerWarnings []string

	turnCtx  context.Context
	turnSpan trace.Span
}

// newEnv loads the session. A store may answer an unknown id with a zero
// Session, as the SessionStore contract allows and agentloopmem does. The
// run is that session regardless, and BuildContext.SessionID is read from
// here: left empty, a capability keyed on the session — a per-session
// InputRequester — could not be built on any fresh session's first turn.
func (l *loop) newEnv(ctx context.Context, req RunRequest, strict bool) (*runEnv, error) {
	sess, err := l.cfg.Sessions.Get(ctx, req.SessionID)
	if err != nil {
		return nil, fmt.Errorf("agentloop: load session: %w", err)
	}
	if sess.ID == "" {
		sess.ID = req.SessionID
	}
	model := sess.Model
	if model == "" {
		model = l.cfg.Model
	}
	return &runEnv{req: req, sess: sess, model: model, strict: strict}, nil
}

// write appends one of the run's steps. In lenient mode a failed Append
// warns and the step still joins the in-memory run, so the run's counters
// and prompt do not depend on the log being writable.
func (l *loop) write(ctx context.Context, env *runEnv, step RunStep) error {
	step.Seq = 0 // the store assigns it
	step.SessionID = env.req.SessionID
	step.RunID = env.runID
	step.CreatedAt = l.cfg.Now()
	// Persisted, unlike the live RunEvent stream — a durable trace a human
	// might review later is exactly the kind of surface Config.Redactor
	// exists to protect, arguably more than the transient callback.
	step.Content = l.cfg.Redactor.Apply(step.Content)
	if step.ToolArgs == nil {
		step.ToolArgs = json.RawMessage(`{}`)
	}
	seq, err := l.cfg.Steps.Append(ctx, step)
	if err != nil {
		if env.strict {
			return fmt.Errorf("agentloop: persist step: %w", err)
		}
		l.emit(env.req.OnEvent, RunEvent{Type: "warning", Content: "persist step failed: " + err.Error()})
	} else {
		step.Seq = seq
	}
	env.run = append(env.run, step)
	env.written = append(env.written, step)
	return nil
}

// buildSandbox builds the run's sandbox and the system prompt that
// describes it. It returns the cleanup to defer, a no-op when the build
// failed.
func (l *loop) buildSandbox(ctx context.Context, env *runEnv) (func(), error) {
	req := env.req
	buildCtx, buildSpan := l.tracer.Start(ctx, spanSandboxBuild)
	sb, cleanup, err := l.cfg.SandboxBuilder.Build(buildCtx, env.sess, req.Scope, func(evt sandbox.Event) {
		l.emit(req.OnEvent, RunEvent{
			Type:    "sandbox_event",
			Content: evt.Summary,
			Args: map[string]any{
				"kind":    string(evt.Kind),
				"summary": evt.Summary,
				"detail":  evt.Detail,
				"result":  evt.Result,
				"payload": evt.Payload,
			},
		})
	})
	if err != nil {
		rerr := redactErr(l.cfg.Redactor, err)
		buildSpan.RecordError(rerr)
		buildSpan.SetStatus(codes.Error, rerr.Error())
	}
	buildSpan.End()
	if err != nil {
		return func() {}, fmt.Errorf("agentloop: build sandbox: %w", err)
	}
	sb.SetPolicy(l.cfg.Policy)
	// Before the prompt is composed, so the declarations name the finish
	// this run honours rather than one it ignores.
	if l.cfg.UserOutput {
		sb.EnableUserOutput()
	}
	env.sb = sb
	env.sysPrompt = composeSystemPrompt(l.cfg.Protocol, l.cfg.Channel, l.cfg.UserOutput, env.sess.SystemPrompt, sb.SystemPrompt())
	if req.Context != "" {
		env.sysPrompt += "\n\n" + req.Context
	}
	return cleanup, nil
}

// start opens a run: the user step, the sandbox, the conversation so far
// (compacted once) and the state the first script receives. The order is
// the one Run always had: a build failure leaves the user step behind.
func (l *loop) start(ctx context.Context, env *runEnv, priorSteps []RunStep, message string) (func(), CallTokens, error) {
	if env.script != "" {
		return l.startProgram(ctx, env, message)
	}
	if err := l.write(ctx, env, RunStep{StepType: "user", Content: message}); err != nil {
		return func() {}, CallTokens{}, err
	}
	l.emit(env.req.OnEvent, RunEvent{Type: "user", Content: message})

	cleanup, err := l.buildSandbox(ctx, env)
	if err != nil {
		return cleanup, CallTokens{}, err
	}

	history, stepOf := rehydrateHistory(priorSteps, l.cfg.HistoryWindow)
	history, spent := l.compactHistory(ctx, env, history, stepOf)
	env.prior = history

	// A session is an agent that outlives any one run, so the run starts
	// from what it kept last time, with the host's InitialState laid over it.
	state, err := startingState(env.sess.Data, env.req.InitialState)
	if err != nil {
		return cleanup, spent, err
	}
	env.state = state
	if len(env.req.InitialState) > 0 {
		// Persisted so that a Step in another process starts from it too.
		if err := l.persistState(ctx, env, state); err != nil {
			return cleanup, spent, err
		}
	}
	return cleanup, spent, nil
}

// startProgram is start for a run whose script the host supplied. Everything
// that can fail without the log is done before the user step, so a failure
// there leaves nothing behind and the host retries with the same Message. What
// can still fail after it (the script step) is completed by advance from the
// script the user step carries. No history is loaded: a program never calls
// the model, so nothing would read it, and compacting it could spend a call.
func (l *loop) startProgram(ctx context.Context, env *runEnv, message string) (func(), CallTokens, error) {
	cleanup, err := l.buildSandbox(ctx, env)
	if err != nil {
		return cleanup, CallTokens{}, err
	}
	state, err := startingState(env.sess.Data, env.req.InitialState)
	if err != nil {
		return cleanup, CallTokens{}, err
	}
	env.state = state
	if len(env.req.InitialState) > 0 {
		if err := l.persistState(ctx, env, state); err != nil {
			return cleanup, CallTokens{}, err
		}
	}
	// The kind and the script are on the user step as well as the script's, so
	// a crash between the two still leaves a run known to be a program, with
	// the script to finish it from. Redacted like the script step's content.
	userArgs := l.marshalTurnArgs(assistantTurnArgs{Kind: kindProgram, Script: l.cfg.Redactor.Apply(env.script)})
	if err := l.write(ctx, env, RunStep{StepType: "user", Content: message, ToolArgs: userArgs}); err != nil {
		return cleanup, CallTokens{}, err
	}
	l.emit(env.req.OnEvent, RunEvent{Type: "user", Content: message})
	if err := l.writeProgramScript(ctx, env, env.script); err != nil {
		return cleanup, CallTokens{}, err
	}
	return cleanup, CallTokens{}, nil
}

// writeProgramScript stores the script step of a program run, with the clock
// and seed its re-runs will see.
func (l *loop) writeProgramScript(ctx context.Context, env *runEnv, script string) error {
	return l.write(ctx, env, RunStep{StepType: "execute_js", Content: script, ToolArgs: l.programArgs()})
}

// resume rebuilds what start left behind for a Step that continues an open
// run. Only the Think phase reads the conversation, so an Act pays for
// neither the history nor a compaction — and must not: a compaction
// checkpoint written after a stored script would hide it from the log's
// "last step is a script" rule.
func (l *loop) resume(ctx context.Context, env *runEnv, before []RunStep) (func(), CallTokens, error) {
	cleanup, err := l.buildSandbox(ctx, env)
	if err != nil {
		return cleanup, CallTokens{}, err
	}
	state, err := startingState(env.sess.Data, nil)
	if err != nil {
		return cleanup, CallTokens{}, err
	}
	env.state = state
	if viewRun(env.run).pending != nil || isProgram(env.run) {
		// A program run never reaches Think, so it has no use for the
		// conversation, and compacting it could spend a model call.
		return cleanup, CallTokens{}, nil
	}

	// Window the steps before the run, then add the run's own checkpoint:
	// appended first, it would push an earlier step out of the window.
	windowed := windowSteps(before, l.cfg.HistoryWindow)
	checkpointed := false
	for _, s := range env.run {
		if s.StepType == StepTypeSummary {
			windowed = append(windowed[:len(windowed):len(windowed)], s)
			checkpointed = true
		}
	}
	history, stepOf := replay(windowed)
	var spent CallTokens
	// A run whose start was compacted durably carries the summary in its own
	// steps and never pays again. One whose compactor left no checkpoint
	// compacts again, as it did at the start.
	if !checkpointed {
		history, spent = l.compactHistory(ctx, env, history, stepOf)
	}
	env.prior = history
	return cleanup, spent, nil
}

// persistState writes the session's state snapshot. A snapshot the store
// refuses is a warning for Run, whose own copy is authoritative, and an
// error for Step, whose next call would otherwise read stale state.
func (l *loop) persistState(ctx context.Context, env *runEnv, state json.RawMessage) error {
	if err := l.cfg.Sessions.UpdateData(ctx, env.req.SessionID, state); err != nil {
		if env.strict {
			return fmt.Errorf("agentloop: persist state: %w", err)
		}
		l.emit(env.req.OnEvent, RunEvent{Type: "warning", Content: "data snapshot persist failed: " + err.Error()})
	}
	return nil
}

// advance runs the run's next phase: the stored script if one is waiting,
// otherwise a model call.
//
// The turn span covers a whole round-trip, so Think leaves it open when it
// wrote a script and Act closes it; a Step call, which does only one of the
// two, closes it on return.
func (l *loop) advance(ctx context.Context, env *runEnv) (StepResult, error) {
	view := viewRun(env.run)
	from := len(env.written)

	var res StepResult
	var err error
	if view.suspended != nil {
		// Never run a script that is stopped at a wait nobody answered.
		return StepResult{Phase: PhaseAct, Outcome: OutcomeSuspended, Status: "suspended", Suspend: &view.suspended.Suspension}, ErrRunSuspended
	}
	if view.pending != nil {
		if env.turnSpan == nil {
			l.openTurn(ctx, env, view.iter-1)
		}
		res, err = l.act(ctx, env, view)
		if res.cut {
			err = l.ctxEnded(ctx, env)
		}
		l.closeTurn(env, err)
		res.Phase = PhaseAct
	} else {
		if isProgram(env.run) {
			// The model is never asked for a program's script. A crash or a
			// failed write between the user step and the script step leaves
			// the script on the user step, and the run goes on from it.
			if script, ok := programScript(env.run); ok {
				if werr := l.writeProgramScript(ctx, env, script); werr != nil {
					return StepResult{Phase: PhaseAct, Outcome: OutcomeContinue}, werr
				}
				r, err := l.advance(ctx, env)
				r.Steps = env.written[from:]
				return r, err
			}
			// No script anywhere (a run from before it was kept) is over
			// rather than handed to Think, which would answer it from a
			// prompt the host never wrote.
			const lost = "program run lost its script"
			if werr := l.write(ctx, env, RunStep{StepType: "error", Content: lost}); werr != nil {
				return StepResult{Phase: PhaseAct, Outcome: OutcomeContinue}, werr
			}
			l.emit(env.req.OnEvent, RunEvent{Type: "error", Content: lost})
			return StepResult{Phase: PhaseAct, Outcome: OutcomeFailed, Status: "error", Steps: env.written[from:]}, fmt.Errorf("agentloop: %s", lost)
		}
		if view.iter >= l.cfg.MaxIterations {
			errMsg := fmt.Sprintf("agent exceeded max iterations (%d) without emitting DONE", l.cfg.MaxIterations)
			if werr := l.write(ctx, env, RunStep{StepType: "error", Content: errMsg}); werr != nil {
				return StepResult{Phase: PhaseThink, Outcome: OutcomeContinue}, werr
			}
			l.emit(env.req.OnEvent, RunEvent{Type: "error", Content: errMsg})
			return StepResult{Phase: PhaseThink, Outcome: OutcomeFailed, Status: "max_iterations", Steps: env.written[from:]}, fmt.Errorf("agentloop: %s", errMsg)
		}
		if ctx.Err() != nil {
			return StepResult{Phase: PhaseThink, Outcome: OutcomeFailed, Status: "error"}, l.ctxEnded(ctx, env)
		}
		l.openTurn(ctx, env, view.iter)
		res, err = l.think(ctx, env, view)
		res.Phase = PhaseThink
		if err != nil || res.Outcome != OutcomeContinue || !pendingScript(env.run) {
			l.closeTurn(env, err)
		}
	}
	res.Steps = env.written[from:]
	return res, err
}

func pendingScript(run []RunStep) bool { return viewRun(run).pending != nil }

// ctxEnded reports why the context ended and says so on the event stream.
func (l *loop) ctxEnded(ctx context.Context, env *runEnv) error {
	if cause := context.Cause(ctx); errors.Is(cause, ErrRunTimeout) {
		l.emit(env.req.OnEvent, RunEvent{Type: "error", Content: cause.Error()})
		return cause
	}
	l.emit(env.req.OnEvent, RunEvent{Type: "error", Content: "context cancelled: " + ctx.Err().Error()})
	return ctx.Err()
}

func (l *loop) openTurn(ctx context.Context, env *runEnv, iter int) {
	env.turnCtx, env.turnSpan = l.tracer.Start(ctx, spanTurn, trace.WithAttributes(
		attribute.Int(attrIteration, iter),
	))
}

func (l *loop) closeTurn(env *runEnv, err error) {
	if env.turnSpan == nil {
		return
	}
	if err != nil {
		rerr := redactErr(l.cfg.Redactor, err)
		env.turnSpan.RecordError(rerr)
		env.turnSpan.SetStatus(codes.Error, rerr.Error())
	}
	env.turnSpan.End()
	env.turnSpan = nil
}

// newRunID names a run. Random rather than derived from the log, so two
// workers starting runs on one session cannot mint the same one.
func newRunID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("agentloop: no entropy for a run id: %v", err))
	}
	return "run_" + hex.EncodeToString(b[:])
}

// functions is the sandbox's declared functions with their parameter names,
// for Config.ReplyAdapter. Read from the prompt the model was given, so an
// adapted call uses exactly the signature the model saw.
func (env *runEnv) functions() Functions {
	if env.fns == nil {
		prompt := ""
		if env.sb != nil {
			prompt = env.sb.SystemPrompt()
		}
		env.fns = FunctionsFromPrompt(prompt)
	}
	return env.fns
}
