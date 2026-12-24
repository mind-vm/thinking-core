package agentloop

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/mind-vm/thinking-core/llm"
)

// prompt assembles one turn's request from the steps: the system prompt,
// the conversation before the run, the run itself, and the digest of
// state. Every message in it comes from a step or from state, never from a
// variable of the process that happens to be driving — that is what makes a
// run resumable and what the golden test holds the loop to.
func (l *loop) prompt(env *runEnv) []llm.Message {
	history := make([]llm.Message, 0, len(env.prior)+len(env.run)*2)
	history = append(history, env.prior...)
	history = append(history, runHistory(env.run)...)
	// Elide stale script bodies: their effect already lives in `state` and
	// the logs (observations), so re-sending the verbatim source every turn
	// is pure triangular accumulation. Keep only the most recent block (for
	// error-retry continuity) plus all logs. Elision starts after the run's
	// own user turn, so an earlier run's real final answer is never
	// overwritten by the placeholder (see shape.go).
	//
	// Not on ChannelTool: every elision rewrites a message the provider had
	// cached, and models copied the placeholder back as their next script.
	if l.cfg.Channel != ChannelTool {
		history = elideStaleCode(history, len(env.prior)+1)
	}
	messages := append([]llm.Message{{Role: "system", Content: env.sysPrompt}}, history...)
	if l.cfg.Language != nil {
		silent := executionResultPrefix + "\n" + silentResult
		for i := range messages {
			if messages[i].Content == silent {
				messages[i].Content = l.say(silent)
			}
		}
	}
	// The shape of the state this turn's script will receive is injected
	// EPHEMERALLY — built fresh each call, never stored — so the digest
	// appears exactly once.
	shape, label := "", "state (shape only):\n"
	if lang := l.cfg.Language; lang == nil {
		shape = dataShape(env.state)
	} else {
		shape, label = lang.Shape(env.state), "variables (names and types only):\n"
	}
	if shape != "" {
		messages = append(messages, llm.Message{
			Role:    "user",
			Content: label + shape,
		})
		if delta := int64(len(env.state)) - int64(len(shape)); delta > 0 {
			env.dataBytes += delta
		}
	}
	return messages
}

// turnArgs is the ToolArgs of a script or correction step. The reply is
// redacted here, before it is stored, because it is replayed to the model
// and the stored script is what runs.
func (l *loop) turnArgs(kind, reply string, sigs []string, tokens CallTokens) json.RawMessage {
	return l.marshalTurnArgs(assistantTurnArgs{Kind: kind, Reply: l.cfg.Redactor.Apply(reply), ThoughtSignatures: sigs, CallTokens: &tokens})
}

// scriptArgs is turnArgs for a script step, which also carries the clock and
// seed its run will see. They are drawn here, when the script is stored,
// because the step is the only thing a later re-run can read them from.
func (l *loop) scriptArgs(reply, adaptedFrom string, sigs []string, tokens CallTokens) json.RawMessage {
	a := assistantTurnArgs{Reply: l.cfg.Redactor.Apply(reply), ThoughtSignatures: sigs, CallTokens: &tokens}
	if adaptedFrom != "" {
		a.AdaptedFrom = l.cfg.Redactor.Apply(adaptedFrom)
	}
	a.ClockMs = l.cfg.Now().UnixMilli()
	var b [8]byte
	if _, err := io.ReadFull(l.cfg.Entropy, b[:]); err == nil {
		a.Seed = binary.LittleEndian.Uint64(b[:])
	}
	return l.marshalTurnArgs(a)
}

// programArgs is scriptArgs for a script the host supplied: the same clock
// and seed, marked so that Act and advance know the model was never asked.
func (l *loop) programArgs() json.RawMessage {
	a := assistantTurnArgs{Kind: kindProgram}
	a.ClockMs = l.cfg.Now().UnixMilli()
	var b [8]byte
	if _, err := io.ReadFull(l.cfg.Entropy, b[:]); err == nil {
		a.Seed = binary.LittleEndian.Uint64(b[:])
	}
	return l.marshalTurnArgs(a)
}

func (l *loop) marshalTurnArgs(a assistantTurnArgs) json.RawMessage {
	b, err := json.Marshal(a)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return b
}

// think asks the model for the next move and writes exactly one step for
// it: a script, a correction, a response, or the error that ended the run.
func (l *loop) think(ctx context.Context, env *runEnv, view runView) (res StepResult, err error) {
	req := env.req
	turnSpan := env.turnSpan

	// response_chunk and script_chunk events bypass l.emit (they're forwarded straight from
	// the LLM client's streaming callback, chunk by chunk) and so can't go
	// through the same redaction path — and can't be redacted chunk-by-chunk
	// at all, since a secret value can split across two chunk boundaries
	// with neither chunk containing the full substring to match against.
	// When a Redactor is configured, suppress live streaming rather than
	// risk a partial leak: newResponseStreamer(nil) still accumulates the
	// full text for the post-stream DONE/JS-fence parsing below, it just
	// emits no incremental events. The complete, redacted text still
	// reaches the caller via the terminal "response" RunEvent.
	streamOnEvent := req.OnEvent
	var onToolCall func(llm.ToolCallDelta)
	if l.cfg.Redactor != nil {
		streamOnEvent = nil
	}
	if l.cfg.Channel == ChannelTool {
		// Prose streams before the call that follows it, so nothing tells a
		// final reply from a remark until the reply is over. The "response"
		// event still carries the whole text. What can be told is the script.
		if streamOnEvent != nil {
			onToolCall = (&scriptStreamer{onEvent: streamOnEvent, tool: l.scriptTag()}).onCall
		}
		streamOnEvent = nil
	}
	streamer := newResponseStreamer(streamOnEvent)

	// The single chokepoint where a prompt is bounded in tokens. Everything
	// that grows it has already happened by here — rehydration, compaction,
	// this run's own turns, elision, the state digest — so this is the only
	// place the real size is knowable.
	messages := l.fitBudget(l.prompt(env), req, turnSpan)

	llmReq := llm.CompletionRequest{Messages: messages, Model: env.model}
	if l.cfg.Channel != ChannelTool {
		llmReq.Messages = l.toLanguage(messages)
	} else {
		// After the budget: it drops whole turns of the text form, and the
		// pairs are made from what it kept.
		llmReq.Messages, llmReq.Tools = toToolChannel(messages, l.scriptTag()), l.tools()
		llmReq.OnToolCall = onToolCall
	}
	// Reserve is only a guarantee if the completion is actually held to it;
	// left unset, a long answer overruns the room the trim just made for it.
	if outCap, ok := l.cfg.ContextBudget.completionCap(); ok {
		llmReq.MaxTokens = &outCap
	}

	llmCtx, llmSpan := l.tracer.Start(env.turnCtx, spanLLMCall, trace.WithAttributes(
		attribute.String(attrModel, env.model),
	))
	resp, err := l.cfg.LLM.Stream(llmCtx, llmReq, streamer.onChunk)
	if err != nil {
		rerr := redactErr(l.cfg.Redactor, err)
		llmSpan.RecordError(rerr)
		llmSpan.SetStatus(codes.Error, rerr.Error())
	} else {
		llmSpan.SetAttributes(
			attribute.Int64(attrPromptTok, int64(resp.InputTokens)),
			attribute.Int64(attrCompleteTok, int64(resp.OutputTokens)),
		)
	}
	llmSpan.End()
	if err != nil {
		// A call cut short by the run's own cap reports the cap: "context
		// deadline exceeded" from inside a model call reads as a host that
		// stopped answering, and it was read that way.
		if cause := context.Cause(ctx); errors.Is(cause, ErrRunTimeout) {
			err = cause
		}
		return l.failThink(ctx, env, err.Error(), llmError(err))
	}
	spent := CallTokens{Prompt: int32(resp.InputTokens), Completion: int32(resp.OutputTokens)}
	// Every exit below, including the ones that end the run, report the
	// call: it happened and cost what it cost.
	defer func() { res.Usage = spent }()

	// Every call is reported before its reply is judged, so an empty or
	// scriptless reply still leaves why it stopped and what it thought.
	l.emit(req.OnEvent, RunEvent{
		Type:    "llm_call",
		Content: resp.Reasoning,
		Args: map[string]any{
			"finish_reason":    resp.FinishReason,
			"reasoning_tokens": resp.ReasoningTokens,
			"content_bytes":    len(resp.Content),
		},
		Tokens: &spent,
	})

	replyText := resp.Content
	sigs := resp.ThoughtSignatures
	cont := StepResult{Outcome: OutcomeContinue}
	jsCode, adaptedFrom, problem := "", "", ""
	native := l.cfg.Channel == ChannelTool && len(resp.ToolCalls) > 0
	if native {
		var r nativeReply
		if l.cfg.Language != nil {
			r = l.readCalls(replyText, resp.ToolCalls)
		} else {
			r = fromToolCalls(replyText, resp.ToolCalls, env.functions())
		}
		replyText, jsCode, adaptedFrom, problem = r.text, r.script, r.adapted, r.problem
		if r.dropped > 0 && problem == "" {
			l.emit(req.OnEvent, RunEvent{Type: "warning", Content: fmt.Sprintf("reply had more than one script call, the first one runs and %d are dropped", r.dropped)})
		}
	}

	// An empty completion (e.g. a reasoning model returning a 0-token reply
	// on a large prompt) is usually transient. Don't mislabel it as a
	// completed answer via the no-fence fallback below — retry a bounded
	// number of times, then surface a real error. Tokens are still counted:
	// the call happened and (if billed) cost something even though it
	// produced nothing.
	if strings.TrimSpace(replyText) == "" {
		if view.emptyRetries < maxEmptyRetries {
			l.emit(req.OnEvent, RunEvent{Type: "warning", Content: "empty model turn, retrying"})
			turnSpan.AddEvent("empty model turn, retrying")
			// Output tokens with no text means the model answered in a form
			// the provider did not pass on as text — Gemini behind an
			// OpenAI-compatible proxy does this with code it emits as a
			// native executable-code part. Resending the same prompt gets
			// the same reply (proxies cache, and the model is close to
			// deterministic), so say what arrived instead.
			reply, correction := "", ""
			if resp.OutputTokens > 0 {
				reply, correction = noTextArrived, emptyReplyCorrection
				if l.cfg.Channel == ChannelTool {
					correction = toolEmptyCorrection
				}
				correction = l.say(correction)
			}
			// The step is written even for a silent retry: it is what makes
			// the call count against MaxIterations and the empty budget.
			if err := l.write(ctx, env, RunStep{
				StepType: StepTypeCorrection, Content: correction,
				ToolArgs: l.turnArgs(correctionEmpty, reply, sigs, spent),
			}); err != nil {
				return StepResult{Outcome: OutcomeContinue}, err
			}
			return cont, nil
		}
		return l.failThink(ctx, env, ErrEmptyResponse.Error(), ErrEmptyResponse)
	}

	// Legacy terminator: a "DONE" marker = final answer. answer() (handled
	// after JS execution) is the documented way to finish; this is a
	// defensive fallback for a model that emits the old marker. Checked
	// before JS extraction so an accidental ```javascript inside the final
	// answer doesn't loop.
	if done, final := ExtractDoneMarker(replyText); done && !native {
		return l.respond(ctx, env, final, sigs, spent)
	}

	if !native {
		replyText, jsCode = l.readReply(replyText)
	}
	if jsCode == "" && !native && l.cfg.ReplyAdapter != nil {
		if out, ok := l.cfg.ReplyAdapter.Adapt(replyText, env.functions()); ok {
			if js := ExtractJSBlock(out); js != "" {
				adaptedFrom, replyText, jsCode = replyText, out, js
			}
		}
	}
	// A copied marker runs as a no-op, so under RequireScript it is
	// corrected like a reply with no script rather than executed.
	copiedMarker := l.cfg.RequireScript && isStaleCodeCopy(jsCode)
	if jsCode == "" || copiedMarker {
		// On ChannelTool a reply without a call is how a model says it is
		// done; before any script has run it can only be a description of
		// what it would do. A call that carried no script is neither.
		mustScript := l.cfg.RequireScript
		if l.cfg.Channel == ChannelTool {
			mustScript = problem != "" || copiedMarker || (mustScript && !ranScript(env.run))
		}
		if mustScript && view.proseRetries < maxProseRetries {
			kind, warning, correction := correctionNoScript, "reply had no script, asking again", correctionFor(replyText, finishInstruction(l.cfg))
			switch {
			case problem != "":
				correction = problem + " Call the javascript tool with your script, and " + finishInstruction(l.cfg) + "."
			case l.cfg.Channel == ChannelTool:
				correction = toolProseCorrection(finishInstruction(l.cfg))
			}
			if copiedMarker {
				kind, warning, correction = correctionStaleCode, "reply copied an elided earlier script, asking again", staleCodeCorrection(finishInstruction(l.cfg))
			}
			l.emit(req.OnEvent, RunEvent{Type: "warning", Content: warning, Args: map[string]any{"reply": replyText}})
			if err := l.write(ctx, env, RunStep{
				StepType: StepTypeCorrection, Content: l.say(correction),
				ToolArgs: l.turnArgs(kind, replyText, sigs, spent),
			}); err != nil {
				return StepResult{Outcome: OutcomeContinue}, err
			}
			return cont, nil
		}
		if mustScript {
			return l.failThink(ctx, env, ErrNoScript.Error(), ErrNoScript)
		}
		if hint := l.checkProse(ctx, env, view, replyText); hint != "" {
			l.emit(req.OnEvent, RunEvent{Type: "warning", Content: "reply had no script and was not accepted as the answer", Args: map[string]any{"reply": replyText}})
			if err := l.write(ctx, env, RunStep{
				StepType: StepTypeCorrection, Content: proseCorrectionNotice + hint,
				ToolArgs: l.turnArgs(correctionProse, replyText, sigs, spent),
			}); err != nil {
				return StepResult{Outcome: OutcomeContinue}, err
			}
			return cont, nil
		}
		// Model answered directly without a fence or a DONE marker. Treat
		// the whole reply as the final response rather than looping
		// pointlessly.
		return l.respond(ctx, env, replyText, sigs, spent)
	}

	// The reply is stored whole, not only its script: Act needs the data
	// blocks around the fence, and the prompt replays the prose.
	if err := l.write(ctx, env, RunStep{
		StepType: "execute_js", Content: jsCode,
		ToolArgs: l.scriptArgs(replyText, adaptedFrom, sigs, spent),
	}); err != nil {
		return StepResult{Outcome: OutcomeContinue}, err
	}
	if adaptedFrom != "" {
		l.emit(req.OnEvent, RunEvent{Type: "reply_adapted", Content: jsCode, Args: map[string]any{"reply": adaptedFrom}})
	}
	l.emit(req.OnEvent, RunEvent{Type: "execute_js", Content: jsCode})
	return cont, nil
}

// llmError wraps a failed model call the way callers have always seen it.
func llmError(err error) error {
	if errors.Is(err, ErrRunTimeout) {
		return err
	}
	return fmt.Errorf("agentloop: llm: %w", err)
}

// failThink ends the run with an error step.
func (l *loop) failThink(ctx context.Context, env *runEnv, content string, err error) (StepResult, error) {
	if werr := l.write(ctx, env, RunStep{StepType: "error", Content: content}); werr != nil {
		return StepResult{Outcome: OutcomeContinue}, werr
	}
	l.emit(env.req.OnEvent, RunEvent{Type: "error", Content: content})
	return StepResult{Outcome: OutcomeFailed, Status: "error"}, err
}

// respond writes and reports a final response step: the exits that need no
// script (a DONE marker, a reply with no fence, done() inside a script) and
// an accepted answer() share it. sigs are the thought signatures of the
// reply text is, when text is the model's own reply rather than output a
// script printed.
// checkProse asks Config.ProseCheck about a final reply without a script and
// returns the hint to send back, empty when the reply stands.
func (l *loop) checkProse(ctx context.Context, env *runEnv, view runView, reply string) string {
	if l.cfg.ProseCheck == nil {
		return ""
	}
	hint, err := l.cfg.ProseCheck(ctx, AnswerCheckInput{Request: env.req, Answer: reply, State: env.state})
	return l.judgeAnswer(env, view, view.iter+1, hint, err)
}

// judgeAnswer bounds what an answer check may do: it returns the hint when
// the run is to go on, and otherwise reports what stays unresolved. used is how
// many of MaxIterations are spent, the reply being judged included.
func (l *loop) judgeAnswer(env *runEnv, view runView, used int, hint string, err error) string {
	limit := l.cfg.MaxAnswerCorrections
	if limit == 0 {
		limit = 1
	}
	warn := ""
	switch {
	case err != nil:
		// A broken checker must not make every run fail: the answer
		// stands and the failure is surfaced instead.
		warn = "answer check failed, answer accepted unchecked: " + redactErr(l.cfg.Redactor, err).Error()
	case strings.TrimSpace(hint) == "":
		return ""
	case (limit > 0 && view.answerCorrections >= limit) || used >= l.cfg.MaxIterations:
		// Out of corrections, or no turn left to act on the hint: accept,
		// but do not drop what the app found.
		warn = "answer accepted with an unresolved check: " + hint
	default:
		return hint
	}
	warn = l.cfg.Redactor.Apply(warn)
	env.answerWarnings = append(env.answerWarnings, warn)
	l.emit(env.req.OnEvent, RunEvent{Type: "warning", Content: warn})
	return ""
}

func (l *loop) respond(ctx context.Context, env *runEnv, text string, sigs []string, spent CallTokens) (StepResult, error) {
	if err := l.write(ctx, env, RunStep{
		StepType:         "response",
		Content:          text,
		ToolArgs:         assistantArgs(sigs),
		PromptTokens:     spent.Prompt,
		CompletionTokens: spent.Completion,
	}); err != nil {
		return StepResult{Outcome: OutcomeContinue}, err
	}
	l.emit(env.req.OnEvent, RunEvent{Type: "response", Content: text, Tokens: &spent})
	return StepResult{
		Outcome:   OutcomeAnswered,
		Status:    "completed",
		FinalText: l.cfg.Redactor.Apply(text),
	}, nil
}
