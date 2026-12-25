package agentloop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/codes"

	"github.com/mind-vm/thinking-core/sandbox"
)

// act runs the script the last step stored and writes what came of it: the
// result, and a response when the script ended the run.
//
// It reads the script and its blocks from the step, never from the model's
// last reply in memory, so a worker that did not see the reply runs the
// same thing.
func (l *loop) act(ctx context.Context, env *runEnv, view runView) (StepResult, error) {
	req := env.req
	pending := view.pending
	args := decodeTurnArgs(pending.ToolArgs)
	jsCode := pending.Content
	reply := args.Reply
	if reply == "" {
		reply = fenceScript(jsCode)
	}
	var spent CallTokens
	if args.CallTokens != nil {
		spent = *args.CallTokens
	}
	// The count of turns before this one: the pending script is already in
	// view.iter, and the budget rules were written against the number
	// spent before it.
	iter := view.iter - 1

	start := time.Now()
	_, jsSpan := l.tracer.Start(env.turnCtx, spanExecuteJS)
	env.sb.SetBlocks(ExtractDataBlocks(reply))
	// The step's own identity, so a call made by this script can be told
	// apart from the same call in another script; Seq 0 (a step the store
	// would not take) means none.
	env.sb.SetSession(sandbox.Session{ID: env.sess.ID, Seq: pending.Seq})
	env.sb.SetDeterminism(replayDeterminism(*pending, args, env.sess.ID))
	// Set per Run, not per sandbox: a pooled sandbox outlives the Loop that
	// configured it.
	env.sb.SetMaxStateBytes(l.cfg.MaxStateBytes)
	// The calls this script already made before it waited are answered from
	// the cache, and the waits already answered are passed through, so the
	// re-run reaches the call it stopped at without repeating anything.
	env.sb.SetReplayCache(l.cfg.CallCache)
	env.sb.SetResolutionSets(resolutionsOf(view.approvals), resolutionsOf(view.resolutions))
	stateIn := env.state
	var logs string
	var ret json.RawMessage
	var execErr error
	var effects []string
	if l.cfg.ScriptCheck != nil {
		if err := l.cfg.ScriptCheck(jsCode); err != nil {
			// Reported like a throw so the retry hint, same-error notice and
			// "state is unchanged" all apply, but nothing has run.
			execErr = fmt.Errorf("script check: %w", err)
		}
	}
	lang := l.cfg.Language
	if execErr == nil && lang == nil {
		// Before the run, so that nothing is half done when it is refused.
		execErr = checkTemplates(jsCode)
	}
	if execErr == nil {
		if lang != nil {
			logs, ret, execErr = lang.Run(ctx, env.sb, jsCode, stateIn, l.cfg.MaxStateBytes)
		} else {
			logs, ret, execErr = env.sb.ExecuteTurnContext(ctx, jsCode, stateIn)
		}
		effects = env.sb.TurnEffects()
	}
	if execErr != nil && ctx.Err() != nil && errors.Is(execErr, ctx.Err()) {
		// Cancelled mid-script. That is not a script bug to feed back to the
		// model, and nothing is written: the stored script stays the next
		// thing to run, and the caller can tell cancellation from failure.
		jsSpan.End()
		return StepResult{Outcome: OutcomeFailed, Status: "error", cut: true}, nil
	}
	var susp *sandbox.Suspension
	if errors.As(execErr, &susp) {
		if pending.Seq > 0 {
			jsSpan.End()
			return l.suspend(ctx, env, pending, susp)
		}
		// No stored identity means no replay cache, so the re-run would do
		// everything before the wait a second time. Better to tell the
		// model than to repeat a side effect.
		execErr = fmt.Errorf("cannot pause here: this script has no stored identity (the log did not take its step), so it could not be re-run safely after waiting for its %s; avoid actions that need a wait this turn", susp.Reason)
	}
	if execErr != nil {
		rerr := redactErr(l.cfg.Redactor, execErr)
		jsSpan.RecordError(rerr)
		jsSpan.SetStatus(codes.Error, rerr.Error())
	}
	jsSpan.End()

	if args.Kind == kindProgram {
		return l.finishProgram(ctx, env, pending, jsCode, ret, execErr)
	}

	resultContent := logs
	var result resultArgs
	if execErr != nil {
		// A failing turn must NOT destroy the carry — keep the state so the
		// model can fix its code and retry with what it already built. The
		// error is sanitized (goja's internal stack noise stripped) and,
		// where a common failure pattern is recognised, given a concrete
		// retry hint — both aimed at breaking the "model repeats the same
		// mistake" attractor rather than reasoning from a raw Go error
		// string. This does NOT end the turn — the model sees the error and
		// retries next iteration — so it is recorded on jsSpan above, not
		// returned as an error here.
		clean, location, hint := l.describeError(execErr, jsCode)
		if l.cfg.Channel == ChannelTool {
			hint = strings.Replace(hint, blockAdvice, pieceAdvice, 1)
		}
		resultContent = "Error: " + clean
		if location != "" {
			resultContent += "\n" + location
		}
		final := l.cfg.FinalError != nil && l.cfg.FinalError(clean)
		if hint == "" && !final && l.cfg.RetryHint != nil {
			hint = l.cfg.RetryHint(clean)
		}
		if hint == "" && !final {
			hint = retryHintForError(clean)
		}
		if hint != "" && !final {
			resultContent += "\n\nRETRY HINT: " + hint
		}
		if clean == view.lastError && !final {
			resultContent += "\n\nThis is the same error as your previous script. Change the approach instead of retrying the same code."
		}
		// Stored even for a final error: the next result compares against it.
		result.Error = clean
		kept := "state is unchanged"
		if lang != nil {
			if kept = "variables are unchanged"; len(ret) > 0 {
				kept = "variables set before the error are kept"
				env.state = ret
			}
		}
		switch {
		case final:
		case len(effects) > 0:
			// Without the list "unchanged" reads as "nothing happened", and
			// the model writes the files again or looks for them.
			resultContent += "\n(" + kept + ". Done before the error, and not undone: " + listEffects(effects) + ". Fix and retry the rest.)"
		default:
			resultContent += "\n(" + kept + " — fix and retry.)"
		}
		// Last, so that the error stays the first thing read. The log is
		// often what explains it, and reading it again costs a turn.
		if strings.TrimSpace(logs) != "" {
			resultContent += "\n\nLogged before the error:\n" + logs
		}
	} else {
		env.state = ret // thread full-fidelity state into the next turn
		// Remarks about what the turn did to state (a Map saved as {}): not
		// errors, so the script's logs stand and the notice follows.
		for _, n := range env.sb.TakeNotices() {
			resultContent += "\n\nNOTICE: " + n
		}
		if lang == nil && len(effects) > 0 && mixesLineBreaks(jsCode) {
			resultContent += "\n\nNOTICE: " + lineBreakNotice
		}
	}
	finalOutput, doneCalled := "", false
	if l.cfg.UserOutput && execErr == nil {
		finalOutput, doneCalled = env.sb.TakeDone()
		if doneCalled && strings.TrimSpace(finalOutput) == "" {
			doneCalled = false
			resultContent += "\n\nNOTICE: exit() was called with nothing printed, so the task is still open. print(...) the result for the user, or pass it as exit(\"message\")."
		}
	}
	answerText, answered := env.sb.TakeAnswer()
	if answered && execErr == nil && strings.TrimSpace(logs) != "" {
		answered = false
		resultContent += l.say(unreadAnswerNotice)
	}
	if answered && l.cfg.AnswerCheck != nil {
		hint, checkErr := l.cfg.AnswerCheck(ctx, AnswerCheckInput{Request: req, Answer: answerText, State: env.state, Logs: logs})
		if hint = l.judgeAnswer(env, view, iter+1, hint, checkErr); hint != "" {
			result.AnswerCorrected = true
			answered = false
			resultContent += answerCorrectionNotice + hint
		}
	}
	if l.cfg.BudgetNotice && l.cfg.MaxIterations-iter-1 == 2 {
		resultContent += "\n\nNOTICE: two replies are left before this task is cut off. If the work is done or nearly done, finish now (" +
			finishInstruction(l.cfg) + "), saying what is finished and what is not."
	}

	if l.cfg.CheckIn != nil && !answered && !doneCalled && iter+1 < l.cfg.MaxIterations {
		result.CheckIn = l.cfg.Redactor.Apply(l.cfg.CheckIn(ctx, CheckInInput{Request: req, Turn: iter + 1, Result: resultContent}))
	}

	// The state goes to the store before the result does. A Step that fails
	// here has written nothing, so its retry runs the script again; the
	// other order would leave a result whose state never arrived.
	// Another language decides itself what a failed script leaves behind.
	stateChanged := (execErr == nil || lang != nil) && len(ret) > 0 && !bytes.Equal(ret, stateIn)
	if stateChanged {
		if err := l.persistState(ctx, env, ret); err != nil {
			return StepResult{Outcome: OutcomeContinue}, err
		}
	}

	resultArgsJSON, err := json.Marshal(result)
	if err != nil {
		resultArgsJSON = json.RawMessage(`{}`)
	}
	if err := l.write(ctx, env, RunStep{
		StepType:         "execute_js_result",
		Content:          resultContent,
		ToolArgs:         resultArgsJSON,
		DurationMs:       int32(time.Since(start).Milliseconds()),
		PromptTokens:     spent.Prompt,
		CompletionTokens: spent.Completion,
	}); err != nil {
		return StepResult{Outcome: OutcomeContinue}, err
	}
	l.emit(req.OnEvent, RunEvent{Type: "execute_js_result", Content: resultContent, Tokens: &spent})
	if result.CheckIn != "" {
		l.emit(req.OnEvent, RunEvent{Type: "check_in", Content: result.CheckIn})
	}
	// Nobody can re-run this script now, so its records are dead weight (and
	// may hold results). Best-effort: a leftover only costs memory.
	_ = l.cfg.CallCache.Forget(ctx, env.sess.ID, pending.Seq)

	if lang == nil && execErr == nil && len(ret) > 0 && string(ret) != "{}" {
		var parsed any
		if err := json.Unmarshal(ret, &parsed); err == nil {
			if m, ok := parsed.(map[string]any); ok {
				l.emit(req.OnEvent, RunEvent{Type: "data_update", Args: m})
			}
		}
	}

	out := StepResult{Outcome: OutcomeContinue}
	if execErr == nil {
		out.State = env.state
	}
	switch {
	case doneCalled:
		// Checked after the snapshot so state is persisted before the run
		// returns.
		r, err := l.respond(ctx, env, finalOutput, nil, spent)
		r.State = out.State
		return r, err
	case answered:
		// answer() inside the script ends the run with its value as the
		// final response — the in-script equivalent of the DONE marker.
		r, err := l.respond(ctx, env, answerText, nil, spent)
		r.State = out.State
		return r, err
	}
	return out, nil
}

// describeError is what the model reads of a failed script. Another language
// has placed its error already.
func (l *loop) describeError(err error, code string) (message, location, hint string) {
	if l.cfg.Language != nil {
		return strings.TrimSpace(err.Error()), "", ""
	}
	return describeScriptError(err.Error(), code, 0)
}

// finishProgram ends a program run after its script ran to completion or
// threw. It writes exactly one step, the terminal one, and none of the
// agent's machinery: there is no model to tell a held answer, a failed check
// or a budget to, and no later turn to carry a result into. One step also
// means a crash cannot leave the run open with no pending script, which the
// next Step would hand to the model.
func (l *loop) finishProgram(ctx context.Context, env *runEnv, pending *RunStep, jsCode string, ret json.RawMessage, execErr error) (StepResult, error) {
	// Forgotten only once the terminal step is stored, as for an agent: a
	// write that failed leaves the run open, its retry runs this script
	// again, and an emptied cache would repeat every side effect before it.
	forget := func() { _ = l.cfg.CallCache.Forget(ctx, env.sess.ID, pending.Seq) }

	if execErr != nil {
		clean, location, _ := l.describeError(execErr, jsCode)
		content := clean
		if location != "" {
			content += "\n" + location
		}
		if err := l.write(ctx, env, RunStep{StepType: "error", Content: content}); err != nil {
			return StepResult{Outcome: OutcomeContinue}, err
		}
		l.emit(env.req.OnEvent, RunEvent{Type: "error", Content: content})
		forget()
		return StepResult{Outcome: OutcomeFailed, Status: "error"}, fmt.Errorf("agentloop: program failed: %s", l.cfg.Redactor.Apply(content))
	}

	// Before the response, as for an agent: a Step that fails here has
	// written nothing, so its retry runs the script again.
	stateIn := env.state
	if len(ret) > 0 && !bytes.Equal(ret, stateIn) {
		if err := l.persistState(ctx, env, ret); err != nil {
			return StepResult{Outcome: OutcomeContinue}, err
		}
	}
	env.state = ret
	// An answer is final here whatever the script logged: the logs have no
	// reader, so there is nothing to hold the answer back for.
	answerText, _ := env.sb.TakeAnswer()
	env.sb.TakeNotices()
	r, err := l.respond(ctx, env, answerText, nil, CallTokens{})
	r.State = env.state
	if err == nil {
		forget()
	}
	return r, err
}

// replayDeterminism is what the stored script's clock and randomness are
// pinned to. A step written before think recorded them falls back to values
// derived from what it does carry (its creation time, and a hash of its
// identity), so even an old log replays the same way twice, though not the
// way its first run happened to see.
func replayDeterminism(step RunStep, args assistantTurnArgs, sessionID string) *sandbox.Determinism {
	clock, seed := args.ClockMs, args.Seed
	if clock == 0 {
		clock = step.CreatedAt.UnixMilli()
	}
	if seed == 0 {
		h := fnv.New64a()
		fmt.Fprintf(h, "%s\x00%d", sessionID, step.Seq)
		seed = h.Sum64()
	}
	return &sandbox.Determinism{Start: time.UnixMilli(clock), Seed: seed}
}

// resolutionsOf turns the resume steps of the pending script into what the
// sandbox gives its calls, with the moment each wait ended.
func resolutionsOf(in map[int]resumeArgs) map[int]sandbox.Resolution {
	if len(in) == 0 {
		return nil
	}
	out := make(map[int]sandbox.Resolution, len(in))
	for idx, r := range in {
		out[idx] = sandbox.Resolution{Kind: string(r.Kind), Value: r.Value, Reason: r.Reason, At: time.UnixMilli(r.AtMs)}
	}
	return out
}
