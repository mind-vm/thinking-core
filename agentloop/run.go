package agentloop

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/redact"
	"github.com/mind-vm/thinking-core/sandbox"
)

// MaxIterations is the default cap on LLM round-trips a single Run will
// make (override via Config.MaxIterations).
const MaxIterations = 20

// maxEmptyRetries bounds how many times a turn that produced NO content
// at all (e.g. a provider returning a 0-token completion on a large
// prompt) is re-issued before the run gives up with ErrEmptyResponse.
// Such empties are usually transient; retrying is cheap and self-heals
// them. Counted against the same Run's MaxIterations budget — no
// separate cap to configure.
const maxEmptyRetries = 2

// ErrEmptyResponse is returned when the model yields no content across
// the allowed retries. Distinct from a normal completion so callers can
// treat it as a retryable failure instead of silently finishing with an
// empty answer.
var ErrEmptyResponse = errors.New("agentloop: model returned an empty response")

// ErrNoScript is returned when a RequireScript loop's corrections run out
// and the model still has not written a script. Nothing ran, so the reply
// is not an answer and must not be reported as a completed run.
var ErrNoScript = errors.New("agentloop: model replied without a script after every correction")

// RunTimeout is the default wall-clock cap on a single Run call
// (override via Config.RunTimeout). It bounds a whole run, every turn of
// it; a single stalled call is the llm client's to catch (see
// llm.Config.IdleTimeout). labs/codeloop found five minutes cutting off
// runs that were working — a thinking model on a host producing 20
// tokens a second spends minutes on one turn — and passed 15 on every
// benchmark run after.
const RunTimeout = 15 * time.Minute

// finalizeTimeout bounds writing a finished run's summary.
const finalizeTimeout = 5 * time.Second

// ErrRunTimeout is returned when a Run reaches Config.RunTimeout. It is
// distinct from the caller's own cancellation, and from a model call
// that failed, so a run cut off by the cap is not read as a stall.
var ErrRunTimeout = errors.New("agentloop: run timeout reached")

// Config wires the dependencies the loop needs.
type Config struct {
	// LLM is the per-Run chat client.
	LLM llm.Client

	// Sessions persists session metadata. Required.
	Sessions SessionStore

	// Steps persists the per-turn trace. Required.
	Steps StepStore

	// SandboxBuilder constructs the sandbox for a Run. Required.
	SandboxBuilder SandboxBuilder

	// Policy decides every host-function call a script makes. Optional; nil
	// installs sandbox.DefaultPolicy (conservative: side effects need a
	// person's approval, and without one are refused).
	Policy sandbox.Policy

	// ScriptCheck vets each script before it runs. A non-nil error means the
	// script is not executed: the model reads "script check: <err>" as the
	// result and rewrites it, exactly as after a throw, with state untouched.
	// It exists so an application can enforce a rule on the source (a banned
	// construct, a size limit) that the sandbox itself cannot express. It
	// runs on every attempt, including a stored script re-acted by another
	// worker, so it must be a pure function of the code. Nil checks nothing.
	ScriptCheck func(code string) error

	// Resolver answers a suspension inside Run, so a host that can wait in
	// the call (a terminal asking a person) never sees one. It may return
	// ErrUnresolved for a suspension it cannot answer; Run then returns
	// ErrRunSuspended with Status "suspended" and the run stays open for
	// Step. Nil resolves sleeps only (ResolveSleep): an approval or an
	// ask() that suspends has no one to ask and ends the run suspended.
	// Step never calls it.
	Resolver Resolver

	// CallCache holds the outcome of every gated call of a script that may
	// still be re-run, so that waiting does not repeat its side effects.
	// Nil installs an in-memory cache per Loop, which is right for Run and
	// for one process; a Step driven across processes, or from a new Loop
	// per call, passes one cache they share (or a persistent one) — with a
	// fresh cache the calls before the suspension happen again on resume.
	CallCache sandbox.CallCache

	// Model is the default chat model when the session has none pinned.
	// Optional; falls back to the LLM client's own default when empty.
	Model string

	// MaxIterations caps LLM round-trips per Run. Zero uses the package
	// default.
	MaxIterations int

	// MaxStateBytes caps the JSON a script may leave in `state` between
	// turns. Zero uses sandbox.DefaultMaxStateBytes (4 MiB); negative
	// removes the cap. A script that exceeds it gets a fixable error and
	// the previous state is kept, as after a throw.
	//
	// Deliberately separate from ContextBudget: state never enters the
	// prompt, so it is a memory and persistence bound, not a context one.
	MaxStateBytes int

	// RunTimeout is the wall-clock cap per Run. Zero uses the package
	// default.
	RunTimeout time.Duration

	// HistoryWindow caps how many prior steps are rehydrated into the
	// LLM context. Zero uses the package default.
	//
	// With a Compactor configured this becomes how much of the past the
	// loop CONSIDERS rather than how much it sends: everything loaded
	// is handed to the Compactor, which decides what survives verbatim.
	// Raising it is how a session gets long-term memory — the prompt
	// stays bounded by the compactor, not by this.
	HistoryWindow int

	// Compactor folds the older part of a long session's history into a
	// summary before the run's turns begin, so early context survives
	// in compressed form instead of falling off the end of
	// HistoryWindow unnoticed.
	//
	// A compaction that reports a CompactResult.Summary is persisted as
	// a StepTypeSummary checkpoint, and later runs rehydrate from that
	// rather than summarizing the same turns again — see
	// rehydrateHistory. The covered steps remain in the trace; only
	// what is replayed to the model changes.
	//
	// Optional; nil keeps the default behaviour — history is truncated
	// to HistoryWindow and the overflow is simply gone. Compaction is
	// best-effort: a Compactor that fails warns and the run proceeds on
	// the uncompacted history.
	Compactor Compactor

	// ContextBudget bounds each turn's prompt in TOKENS, as a hard
	// backstop under HistoryWindow and Compactor — both of which count
	// MESSAGES and so cannot tell a forty-token turn from a
	// four-thousand-token one. Optional; the zero value is disabled and
	// preserves the prior behaviour exactly.
	//
	// Enabling it is what turns a context overflow from a provider
	// error (or a silent server-side truncation) into a deliberate,
	// observable trim: the oldest turns are dropped, the model is told
	// how many, and a "budget_trimmed" event reports it. Set
	// MaxTokens to the window the model is actually SERVED with — for a
	// local runtime that is the server's configured context size, not
	// the figure on the model card.
	ContextBudget ContextBudget

	// RetryHint, when set, is asked first for the hint that follows a
	// script's error: the host knows its own API (its names, how they are
	// called) and the generic hints do not. An empty answer falls back to
	// them.
	RetryHint func(errMsg string) string

	// FinalError, when set, names the script errors that are an answer
	// rather than a mistake: a refusal the host made on purpose (the user
	// declined, no one is there to approve). For those the model is given
	// the error alone, with no retry hint and no "fix and retry" footer, so
	// the host's "do not retry" is not contradicted. Nil treats every
	// error as one to fix.
	FinalError func(errMsg string) bool

	// Now is a clock seam for tests. Nil uses time.Now.
	Now func() time.Time

	// Entropy is where a script's seed (Math.random) is drawn from, when the
	// script is stored. Nil uses crypto/rand. A simulation passes a seeded
	// reader so that N runs of one scenario see the same dice. It is read on every
	// script step without a lock, so a seeded reader must not be shared between
	// concurrent runs: one reader per run (per Loop). It is a seam
	// rather than a fixed seed because production must keep drawing fresh ones.
	Entropy io.Reader

	// TracerProvider produces spans for each Run — one root span per
	// call plus child spans for sandbox build, each turn, its LLM call,
	// and its JS execution. Optional; nil installs a no-op tracer, so
	// leaving this unset costs a few allocations and produces no spans.
	// Wire in an OTel SDK TracerProvider (e.g. configured with an OTLP
	// exporter pointed at a Jaeger collector) to observe Run calls in
	// production — nothing else in this package needs to change.
	TracerProvider trace.TracerProvider

	// Redactor strips known secret values out of every surface this
	// package writes free text to: RunEvent (Content and Args, before
	// OnEvent sees it), RunResult.FinalText, persisted RunStep.Content
	// (via Steps.Append), the execution result the model reads next turn,
	// and error messages recorded on a span.
	// Optional; nil is a safe no-op (see redact.Redactor) — the
	// defense-in-depth case this exists for is a script that logs a
	// fetched credential (log(secret("KEY")), or a fetch() response
	// that echoes one back) and would otherwise carry it into
	// whatever OnEvent forwards to, the persisted trace, or a trace
	// backend. Build one with redact.FromSecrets over the secret
	// values your capabilities can return this session.
	//
	// One trade-off: setting this suppresses "response_chunk" and
	// "script_chunk" events (live token-by-token streaming). A secret can split across two
	// chunk boundaries with neither chunk containing the whole value to
	// match against, so per-chunk redaction can't be made safe — the
	// complete, redacted text still arrives via the terminal "response"
	// event instead.
	Redactor *redact.Redactor

	// RequireScript sends a reply with neither a code fence nor a DONE
	// marker back to the model as a correction instead of accepting it
	// as the answer, up to maxProseRetries times, then fails the run with
	// ErrNoScript. An agent whose work is in its workspace otherwise
	// "finishes" by describing what it would do. Optional; false keeps
	// prose-as-final.
	RequireScript bool

	// Channel is how the model sends its scripts: as a fenced block in the
	// reply (ChannelText, the zero value) or as the argument of a native
	// tool (ChannelTool). It is a choice per model and not a seam, because
	// the prompt, the parsing and the replayed history have to agree on it.
	//
	// On ChannelTool earlier scripts of a run stay in the prompt instead of
	// being elided, so the provider's cached prefix survives; set
	// ContextBudget to bound a long run. A reply without a call ends the
	// run, under RequireScript only once a script has run.
	Channel Channel

	// Language is what the model writes its scripts in; nil is JavaScript.
	// It cannot be combined with UserOutput or ReplyAdapter, which speak
	// JavaScript.
	Language Language

	// ReplyAdapter rewrites a reply that carries no script but a native
	// tool call (DeepSeek's DSML, Qwen's XML, Hermes JSON, GLM, Kimi) into
	// the script that call means, before the loop looks for one. The run
	// then stores and replays the rewritten reply; the original stays in the
	// step's ToolArgs. Nil leaves such a reply to RequireScript or to
	// prose-as-final. NativeToolCalls knows every family this package has an
	// adapter for.
	ReplyAdapter ReplyAdapter

	// Protocol replaces TextEmissionSystemPrompt at the head of the
	// composed system prompt, for an agent that states the reply contract
	// in its own words. The sandbox API is still appended after it.
	// Optional; empty keeps the default.
	Protocol string

	// UserOutput gives scripts a channel to the user and a way to finish:
	// print(...) writes the task's result, console.log stays the model's own
	// view, and done(message?) or exit(message?) ends the run after the
	// script, answering with everything printed plus the message. A done()
	// with nothing to say is refused with a notice. Optional; false keeps
	// print as an alias of log.
	UserOutput bool

	// BudgetNotice tells the model, in the result of the script that leaves
	// two calls, that the run is about to be cut off, so work that is done
	// gets reported instead of lost to the cap. Optional.
	BudgetNotice bool

	// AnswerCheck lets the application check the model's answer() before
	// the run ends, for example to verify the numbers it states against
	// the query results of this run. A non-empty hint means the answer is
	// not final: the hint reaches the model in the next user turn and the
	// run continues. An empty hint accepts the answer.
	//
	// It runs after the held-answer rule (an answer held for unread logs
	// never reaches it) and only for answer(), not for done()/exit() or a
	// reply without a script (see ProseCheck). Optional; nil keeps answer() final.
	AnswerCheck func(ctx context.Context, in AnswerCheckInput) (hint string, err error)

	// ProseCheck is AnswerCheck for a run that ends without answer(): with a
	// reply that has no script, taken as the final text. It is apart because
	// that text may be no answer at all. A model that plans aloud ("Now let
	// me design the fix: …") and forgets the call has ended its run in the
	// middle of the work, and it reads as completed. Optional; nil takes the
	// reply as it is. It shares MaxAnswerCorrections with AnswerCheck.
	ProseCheck func(ctx context.Context, in AnswerCheckInput) (hint string, err error)

	// CheckIn lets the application speak up between two scripts, for a run
	// that goes on without getting anywhere: the model has no count of its
	// turns and does not notice. It is called after every script that did not
	// end the run; a non-empty text reaches the model after the script's result.
	//
	// It becomes a user turn, and not a line in the result, because some models
	// reason after a user turn and hardly ever after a tool's result: glm-5.3-flash
	// did at 15 of 15 stuck points, against 7 of 15 with a note in the
	// result (measured on a coding agent, 2026-12-22). Optional.
	CheckIn func(ctx context.Context, in CheckInInput) string

	// MaxAnswerCorrections bounds how many times AnswerCheck may send a
	// run back. Zero means 1; negative means unlimited, still bounded by
	// MaxIterations. Once it is spent, or no iteration is left to act on a
	// hint, the answer is accepted and the hint is reported as a "warning"
	// event and in RunResult.AnswerWarnings instead.
	MaxAnswerCorrections int
}

// CheckInInput is what Config.CheckIn sees.
type CheckInInput struct {
	// Request is the run's request, so the app knows session and tenant.
	Request RunRequest
	// Turn is how many model turns the run has used, this script included.
	Turn int
	// Result is what the model is about to read about this script: its output
	// or its error. Empty when nothing came back.
	Result string
}

// AnswerCheckInput is what Config.AnswerCheck sees. It is a struct so that
// handing the checker more later does not break existing callers.
type AnswerCheckInput struct {
	// Request is the run's request, so the app knows session and tenant.
	Request RunRequest
	// Answer is the value the model passed to answer().
	Answer string
	// State is the carried state at answer time.
	State json.RawMessage
	// Logs is what the answering script logged. Empty for a successful
	// turn (the held-answer rule takes those), but a script that threw
	// after answer() can have logs.
	Logs string
}

// answerCorrectionNotice frames an AnswerCheck hint for the model: it must
// say that the app, not the model, found the problem, so the model fixes
// the answer instead of arguing with its own earlier turn.
const answerCorrectionNotice = "\n\nNOTICE: answer() was not accepted, so the task is still open: the application checked your answer and found a problem to fix. "

// proseCorrectionNotice is the same for a reply without a script.
const proseCorrectionNotice = "NOTICE: your reply called nothing and was not accepted as the final answer, so the task is still open. "

// maxProseRetries bounds how many times a RequireScript loop corrects a
// reply that carried no script before failing the run.
const maxProseRetries = 2

// finishInstruction is how a correction tells the model to end the task:
// the documented way for this loop, so a correction never teaches a
// primitive the prompt no longer mentions.
func finishInstruction(cfg Config) string {
	switch {
	case cfg.UserOutput:
		return "print(...) what the user should see and call exit()"
	}
	return "call answer(result) when you have the result"
}

// proseCorrection is the user turn a RequireScript loop sends back after
// a reply with no script. It names what was wrong and what to do instead.
func proseCorrection(finish string) string {
	return "Your reply contained no ```javascript block, so nothing ran and nothing was looked at. " +
		"Do not describe what you would do and do not ask for the files: the workspace is already reachable through the Sandbox API. " +
		"Reply with one ```javascript block, and " + finish + "."
}

// emptyReplyCorrection follows a reply that used output tokens but arrived
// with no text.
const emptyReplyCorrection = "Your reply arrived empty: nothing you wrote reached the sandbox. Write the script as text, in one ```javascript fenced block, and nothing else."

// staleCodeCorrection is sent after a reply that copied the placeholder
// standing in for an earlier script.
func staleCodeCorrection(finish string) string {
	return "Your reply repeated the placeholder that stands in for an earlier script, so nothing ran. " +
		"That script's output is already above and what it kept is in state. " +
		"Write the next script, the one that moves the task forward, and " + finish + "."
}

// toolCallRe recognises the native tool-call formats models are trained
// on — Qwen/Hermes XML, function-call JSON, and the invoke-element markup
// (DeepSeek's DSML, `<invoke name="…">` in function_calls) — capturing the
// name. The invoke form matches with any tag prefix because DSML puts a
// full-width-bar marker inside the tag.
var toolCallRe = regexp.MustCompile(`<function=([A-Za-z_$][\w$.]*)>|<tool_call>\s*\{\s*"name"\s*:\s*"([A-Za-z_$][\w$.]*)"|"(?:name|function)"\s*:\s*"([A-Za-z_$][\w$.]*)"\s*,\s*"(?:arguments|parameters)"|<[^<>]*\binvoke\s+name="([A-Za-z_$][\w$.]*)"`)

// correctionFor is the correction for a reply with no script. A reply that
// tried to make a native tool call is told so by name, because the model
// believes it acted: a generic "no script" reads to it as a broken tool.
func correctionFor(reply string, finish string) string {
	m := toolCallRe.FindStringSubmatch(reply)
	if m == nil && !strings.Contains(reply, "<tool_call>") {
		return proseCorrection(finish)
	}
	name := "the function"
	for i := 1; i < len(m); i++ {
		if m[i] != "" {
			name = "`" + m[i] + "`"
			break
		}
	}
	return "Your reply was a tool call to " + name + ", and there is no tool-calling channel here, so nothing ran. " +
		"Sandbox API functions are ordinary JavaScript: call " + name + " inside one ```javascript block, " +
		"console.log what you need to see, and " + finish + "."
}

// SandboxBuilder produces the sandbox for one Run. The loop calls it
// once per Run with the per-run scope so capabilities can resolve
// scoped state.
type SandboxBuilder interface {
	// Build returns the sandbox + a cleanup func the loop defers.
	Build(ctx context.Context, sess Session, scope Scope, onEvent sandbox.OnEvent) (*sandbox.Sandbox, func(), error)
}

// loop is the default Loop implementation.
type loop struct {
	cfg    Config
	tracer trace.Tracer
}

// New constructs the default Loop from Config. Required fields: LLM,
// Sessions, Steps, SandboxBuilder. Missing fields panic at construction
// so misconfigurations surface at boot, not on the first request.
func New(cfg Config) Loop {
	if cfg.LLM == nil {
		panic("agentloop: Config.LLM is required")
	}
	if cfg.Sessions == nil {
		panic("agentloop: Config.Sessions is required")
	}
	if cfg.Steps == nil {
		panic("agentloop: Config.Steps is required")
	}
	if cfg.SandboxBuilder == nil {
		panic("agentloop: Config.SandboxBuilder is required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Entropy == nil {
		cfg.Entropy = rand.Reader
	}
	if cfg.MaxIterations <= 0 {
		cfg.MaxIterations = MaxIterations
	}
	if cfg.RunTimeout <= 0 {
		cfg.RunTimeout = RunTimeout
	}
	if cfg.HistoryWindow <= 0 {
		cfg.HistoryWindow = HistoryWindow
	}
	// A reserve that swallows the whole window leaves no room for the
	// prompt, so every request would be "over budget" from the first
	// turn. That is a configuration error, not a degraded mode, and it
	// surfaces at boot like the missing-dependency panics above.
	if cfg.ContextBudget.enabled() && cfg.ContextBudget.allowance() <= 0 {
		panic("agentloop: Config.ContextBudget.Reserve leaves no room for the prompt")
	}
	if cfg.Language != nil && (cfg.UserOutput || cfg.ReplyAdapter != nil) {
		panic("agentloop: Config.Language cannot be combined with UserOutput or ReplyAdapter")
	}
	if cfg.CallCache == nil {
		cfg.CallCache = sandbox.NewMemoryCallCache()
	}
	if cfg.Policy == nil {
		cfg.Policy = sandbox.DefaultPolicy{}
		slog.Info("agentloop: no Policy configured — installing conservative sandbox.DefaultPolicy")
	}
	return &loop{cfg: cfg, tracer: resolveTracer(cfg.TracerProvider)}
}

// Run drives the reasoning loop for one user message. See the package
// doc for the protocol.
//
// It is a thin driver over the same phases Step exposes: the one thing it
// keeps that Step does not is the sandbox, built once and reused across
// phases, because here nothing can crash between them. Every other fact
// about the run is read off its steps, so a Run and a chain of Step calls
// put identical prompts in front of the model.
func (l *loop) Run(ctx context.Context, req RunRequest) (result RunResult, err error) {
	ctx, cancel := context.WithTimeoutCause(ctx, l.cfg.RunTimeout,
		fmt.Errorf("%w after %s — raise Config.RunTimeout for a slow host", ErrRunTimeout, l.cfg.RunTimeout))
	defer cancel()

	ctx, span := l.tracer.Start(ctx, spanRun, trace.WithAttributes(
		attribute.String(attrSessionID, req.SessionID),
	))
	defer func() {
		if err != nil {
			rerr := redactErr(l.cfg.Redactor, err)
			span.RecordError(rerr)
			span.SetStatus(codes.Error, rerr.Error())
		}
		span.SetAttributes(
			attribute.String(attrStatus, result.Status),
			attribute.Int(attrSteps, result.Steps),
			attribute.Int64(attrPromptTok, int64(result.Tokens.Prompt)),
			attribute.Int64(attrCompleteTok, int64(result.Tokens.Completion)),
		)
		span.End()
	}()

	runStart := l.cfg.Now()

	env, err := l.newEnv(ctx, req, false)
	if err != nil {
		return RunResult{}, err
	}
	env.runID = newRunID()

	priorSteps, err := l.cfg.Steps.LastN(ctx, req.SessionID, l.cfg.HistoryWindow)
	if err != nil {
		// History is best-effort: a flaky read shouldn't deny the run
		// its turn. Surface via the event stream and continue with an
		// empty history.
		l.emit(req.OnEvent, RunEvent{Type: "warning", Content: "history rehydrate failed: " + err.Error()})
		priorSteps = nil
	}

	var tokens CallTokens
	var final string
	finalize := func(status string) RunResult {
		summary := FinalizeSummary{
			Status:           status,
			PromptTokens:     tokens.Prompt,
			CompletionTokens: tokens.Completion,
			StepCount:        int32(len(env.written)),
			DurationMs:       int32(time.Since(runStart).Milliseconds()),
			DataBytesCarried: env.dataBytes,
		}
		// A cancelled run is over too, and its status and cost are what a
		// session list shows of it. Bounded, because the caller that
		// cancelled is waiting.
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalizeTimeout)
		defer cancel()
		if err := l.cfg.Sessions.Finalize(fctx, req.SessionID, summary); err != nil {
			l.emit(req.OnEvent, RunEvent{Type: "warning", Content: "finalize failed: " + err.Error()})
		}
		return RunResult{
			SessionID:    req.SessionID,
			RunID:        env.runID,
			FinalText:    l.cfg.Redactor.Apply(final),
			Steps:        len(env.written),
			Status:       status,
			SystemPrompt: env.sysPrompt,
			Tokens: TokenUsage{
				Prompt:     summary.PromptTokens,
				Completion: summary.CompletionTokens,
			},
			DataBytesCarried: env.dataBytes,
			AnswerWarnings:   env.answerWarnings,
		}
	}

	l.warnAbandoned(ctx, env, priorSteps)
	cleanup, startUsage, err := l.start(ctx, env, priorSteps, req.Message)
	defer cleanup()
	tokens.Prompt += startUsage.Prompt
	tokens.Completion += startUsage.Completion
	if err != nil {
		return finalize("error"), err
	}

	for {
		step, err := l.advance(ctx, env)
		tokens.Prompt += step.Usage.Prompt
		tokens.Completion += step.Usage.Completion
		if step.FinalText != "" {
			final = step.FinalText
		}
		switch {
		case err != nil:
			status := step.Status
			if status == "" {
				status = "error"
			}
			return finalize(status), err
		case step.Outcome == OutcomeAnswered:
			out := finalize("completed")
			l.emitDone(req, out)
			return out, nil
		case step.Outcome == OutcomeSuspended:
			r, rerr := l.resolve(ctx, *step.Suspend)
			if errors.Is(rerr, ErrUnresolved) {
				// Not failed: the run is open and a Step with a Resume
				// continues it, once something can answer.
				out := finalize("suspended")
				out.Suspend = step.Suspend
				return out, ErrRunSuspended
			}
			if rerr != nil {
				return finalize("error"), rerr
			}
			if r.Call == (sandbox.CallRef{}) {
				r.Call = step.Suspend.Call
			}
			if aerr := l.appendResume(ctx, env, viewRun(env.run), r); aerr != nil {
				return finalize("error"), aerr
			}
		}
	}
}

// unreadAnswerNotice follows the log of a script that also called
// answer(): the answer is held, and the model reads what it logged before
// it finishes. The run ends on an answer() from a script that logs nothing.
//
// A small model reads answer() as a report on the step it just took:
// gemini-3.5-flash-lite listed the workspace and answered "Listed the
// files" in up to 12 of 12 runs of a dashboard request, and, when only
// that first answer was held, answered "Read the first lines of
// orders.csv" from the next script instead. No wording of the prompt
// fixed it reliably — one unrelated sentence in a pack's docs moved the
// same request between 0 and 12 of 12. Holding the answer does not
// depend on wording. What it costs a model that meant to finish is one
// turn, and only when it logged in the same script: a log the model never
// reads is one it did not need.
const unreadAnswerNotice = "\n\nNOTICE: answer() was held, so the task is still open: this script also logged the output above, which you had not read yet. Carry on from it; to finish, call answer(result) in a script that logs nothing."

func (l *loop) emitDone(req RunRequest, result RunResult) {
	l.emit(req.OnEvent, RunEvent{
		Type: "done",
		Summary: &RunSummary{
			SessionID:        req.SessionID,
			Steps:            result.Steps,
			DataBytesCarried: result.DataBytesCarried,
			Tokens: struct {
				Prompt     int32 `json:"prompt"`
				Completion int32 `json:"completion"`
			}{Prompt: result.Tokens.Prompt, Completion: result.Tokens.Completion},
		},
	})
}

// emit forwards a RunEvent to the request's callback when non-nil.
// emit redacts evt (a no-op when Config.Redactor is nil) and forwards
// it to fn when non-nil. The one choke point every RunEvent passes
// through, so this is the one place redaction needs to be wired in.
func (l *loop) emit(fn func(RunEvent), evt RunEvent) {
	if fn == nil {
		return
	}
	fn(redactEvent(l.cfg.Redactor, evt))
}

// redactEvent applies r to evt's free-text surfaces: Content directly,
// and Args by marshaling to JSON, redacting the bytes, and
// unmarshaling back — catching a secret at any nesting depth without
// walking Args field by field (see the redact package doc comment).
// Falls back to the original Args on any marshal/unmarshal error
// rather than dropping the event's data.
func redactEvent(r *redact.Redactor, evt RunEvent) RunEvent {
	if r == nil {
		return evt
	}
	evt.Content = r.Apply(evt.Content)
	if evt.Args != nil {
		if raw, err := json.Marshal(evt.Args); err == nil {
			var out map[string]any
			if json.Unmarshal(r.ApplyBytes(raw), &out) == nil {
				evt.Args = out
			}
		}
	}
	return evt
}

// fitBudget applies Config.ContextBudget to one turn's assembled
// request, returning what to send.
//
// A trim is reported, never silent: dropping the early conversation is
// exactly the kind of degradation that otherwise shows up much later
// as an agent that has forgotten what it was asked. The event carries
// the numbers an operator needs to decide whether to raise the window,
// register fewer packs, or lower HistoryWindow so compaction — which
// preserves meaning, unlike this — does the work instead.
func (l *loop) fitBudget(messages []llm.Message, req RunRequest, span trace.Span) []llm.Message {
	fit := l.cfg.ContextBudget.fit(messages)
	if !l.cfg.ContextBudget.enabled() {
		return fit.Messages
	}
	span.SetAttributes(
		attribute.Int(attrBudgetTokens, fit.Tokens),
		attribute.Int(attrBudgetAllowance, l.cfg.ContextBudget.allowance()),
		attribute.Int(attrBudgetDropped, fit.Dropped),
	)
	if fit.Dropped > 0 {
		l.emit(req.OnEvent, RunEvent{
			Type: "budget_trimmed",
			Args: map[string]any{
				"messages_dropped": fit.Dropped,
				"estimated_tokens": fit.Tokens,
				"allowance":        l.cfg.ContextBudget.allowance(),
			},
		})
	}
	if fit.Over {
		// Nothing droppable is left, so this warns and sends anyway
		// rather than failing the run: the request may still succeed
		// (the estimate is deliberately pessimistic), and a provider
		// error is a better outcome than refusing to try.
		l.emit(req.OnEvent, RunEvent{
			Type: "warning",
			Content: fmt.Sprintf(
				"context budget: prompt is ~%d tokens against an allowance of %d with nothing left to drop — the system prompt and current turn alone exceed the window",
				fit.Tokens, l.cfg.ContextBudget.allowance()),
		})
	}
	return fit.Messages
}

// compactHistory hands the rehydrated history to Config.Compactor,
// returning what the run should actually send.
//
// Compaction is best-effort in both directions. A failure warns and
// returns the history untouched rather than denying the run its turn —
// a larger prompt beats no answer — and a Compactor that returns
// nothing is treated the same way, since dropping the conversation
// silently is the one outcome worse than not compacting.
//
// The compactor's own token spend is folded into the run's usage on
// every path, including the error path: a provider call that produced
// an unusable summary still cost what it cost, and a Run whose reported
// usage omitted it would understate the session.
func (l *loop) compactHistory(ctx context.Context, env *runEnv, history []llm.Message, stepOf []int64) ([]llm.Message, CallTokens) {
	req := env.req
	if l.cfg.Compactor == nil {
		return history, CallTokens{}
	}
	ctx, span := l.tracer.Start(ctx, spanCompact)
	defer span.End()

	before := len(history)
	res, err := l.cfg.Compactor.Compact(ctx, history)
	spent := CallTokens{Prompt: res.Tokens.Prompt, Completion: res.Tokens.Completion}
	if err != nil {
		rerr := redactErr(l.cfg.Redactor, err)
		span.RecordError(rerr)
		span.SetStatus(codes.Error, rerr.Error())
		l.emit(req.OnEvent, RunEvent{Type: "warning", Content: "history compaction failed: " + err.Error()})
		return history, spent
	}
	if len(res.Messages) == 0 && before > 0 {
		l.emit(req.OnEvent, RunEvent{Type: "warning", Content: "history compaction returned nothing; keeping history"})
		return history, spent
	}

	// Persist the summary as a checkpoint so the NEXT Run rehydrates
	// from it instead of paying to summarize the same turns again. A
	// compactor that left Summary empty compacts for this run only; a
	// failure to record the checkpoint costs that saving and nothing
	// else, so it warns rather than failing the run.
	persisted := false
	if res.Summary != "" {
		if retain, ok := retainFromSeq(res.RetainedFrom, stepOf); ok {
			marker, err := json.Marshal(CompactionCheckpoint{RetainFromSeq: retain})
			if err != nil {
				l.emit(req.OnEvent, RunEvent{Type: "warning", Content: "compaction checkpoint not persisted: " + err.Error()})
			} else {
				if err := l.write(ctx, env, RunStep{
					StepType: StepTypeSummary,
					Content:  res.Summary,
					ToolArgs: marker,
				}); err != nil {
					l.emit(req.OnEvent, RunEvent{Type: "warning", Content: "compaction checkpoint not persisted: " + err.Error()})
				} else {
					persisted = true
					span.SetAttributes(attribute.Int64(attrCompactRetainFrom, int64(retain)))
				}
			}
		}
	}

	after := len(res.Messages)
	span.SetAttributes(
		attribute.Int(attrCompactBefore, before),
		attribute.Int(attrCompactAfter, after),
	)
	if after < before {
		l.emit(req.OnEvent, RunEvent{
			Type: "compacted",
			Args: map[string]any{"messages_before": before, "messages_after": after, "persisted": persisted},
		})
	}
	return res.Messages, spent
}

// retainFromSeq translates a compactor's message-space RetainedFrom
// into the Seq a checkpoint must name, using the step each rehydrated
// message came from.
//
// It reports false when there is no checkpoint worth writing: a
// RetainedFrom of zero or less means the compaction folded nothing
// away, and recording a checkpoint that covers nothing would replay a
// summary alongside the very history it summarizes.
func retainFromSeq(retainedFrom int, stepOf []int64) (int64, bool) {
	if retainedFrom <= 0 || len(stepOf) == 0 {
		return 0, false
	}
	if retainedFrom >= len(stepOf) {
		// Everything was folded away, so the retained history starts
		// after the last step that had a message. Seqs only grow, so
		// one past it is earlier than anything written later.
		return stepOf[len(stepOf)-1] + 1, true
	}
	return stepOf[retainedFrom], true
}

// startingState is the state a Run's first script receives: the
// session's last snapshot, with the top-level keys of initial laid over
// it. The host names what is at hand now, so its keys win; whatever else
// the agent kept stays. Either may be empty.
//
// A snapshot that is not a JSON object is dropped rather than failing
// the run: the store holds what an earlier version of the loop saved,
// and an agent that starts empty is better than one that cannot start.
// A malformed InitialState is the caller's mistake in this call, and
// says so.
func startingState(carried, initial json.RawMessage) (json.RawMessage, error) {
	state := map[string]json.RawMessage{}
	if len(carried) > 0 {
		if err := json.Unmarshal(carried, &state); err != nil || state == nil {
			state = map[string]json.RawMessage{}
		}
	}
	if len(initial) > 0 {
		var over map[string]json.RawMessage
		if err := json.Unmarshal(initial, &over); err != nil || over == nil {
			return nil, fmt.Errorf("agentloop: InitialState must be a JSON object: %s", truncateForError(initial))
		}
		for k, v := range over {
			state[k] = v
		}
	}
	if len(state) == 0 {
		return json.RawMessage("{}"), nil
	}
	out, err := json.Marshal(state)
	if err != nil {
		return nil, fmt.Errorf("agentloop: starting state: %w", err)
	}
	return out, nil
}

// truncateForError keeps a bad value readable in an error message
// without pasting a megabyte of it.
func truncateForError(raw json.RawMessage) string {
	const max = 80
	if len(raw) <= max {
		return string(raw)
	}
	return string(raw[:max]) + "…"
}
