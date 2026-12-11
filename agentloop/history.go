package agentloop

import (
	"strings"

	"github.com/mind-vm/thinking-core/llm"
)

// HistoryWindow is the default cap on how many prior steps the loop
// replays into the LLM's context window (override via
// Config.HistoryWindow). Roughly the last several user turns of full
// reasoning trails before the oldest start to drop — beyond this the
// prompt gets expensive and the model loses the user's actual question
// in the noise.
const HistoryWindow = 80

// rehydrateHistory converts the loop's persisted RunSteps into the
// []llm.Message slice the LLM sees as the conversation, so
// multi-turn chat works across separate Run calls. Only step types that
// map cleanly to LLM turns are replayed; "error" rows stay in the trace
// but don't feed back to the model.
//
// Window: the most recent `window` steps are kept in chronological
// order (non-positive falls back to the HistoryWindow default). Sessions
// shorter than the window replay in full.
//
// Compaction checkpoints: when the loaded steps contain a
// StepTypeSummary checkpoint, its summary is replayed in place of every
// step it covers, and history resumes at the step its marker names.
// That is what stops a compacted session from being summarized again on
// every Run. Only the most recent checkpoint is replayed — an older
// one's content was itself folded into the newer summary, so replaying
// both would double it.
//
// The second return value is the Seq each message came from,
// positionally aligned with the first. compactHistory needs it to
// translate a compactor's message-space split back into the Seq a new
// checkpoint has to name.
func rehydrateHistory(steps []RunStep, window int) ([]llm.Message, []int64) {
	return replay(windowSteps(steps, window))
}

// windowSteps keeps the most recent window steps. A run being resumed
// windows the steps before its own start and only then appends its own
// checkpoint: windowing after would let the checkpoint push a step out.
func windowSteps(steps []RunStep, window int) []RunStep {
	if window <= 0 {
		window = HistoryWindow
	}
	if len(steps) > window {
		return steps[len(steps)-window:]
	}
	return steps
}

// replay turns already-windowed steps into messages; see rehydrateHistory.
func replay(steps []RunStep) ([]llm.Message, []int64) {
	summary, retainFrom, at, compacted := lastCheckpoint(steps)

	out := make([]llm.Message, 0, len(steps)+1)
	stepOf := make([]int64, 0, len(steps)+1)
	if compacted {
		out = append(out, llm.Message{Role: "user", Content: summary})
		stepOf = append(stepOf, at)
	}
	for _, step := range steps {
		// A checkpoint is not a conversational turn, and only the most
		// recent one is replayed — handled above.
		if step.StepType == StepTypeSummary {
			continue
		}
		// Everything the checkpoint covers is represented by its summary.
		if compacted && step.Seq < retainFrom {
			continue
		}
		role, text, ok := stepToTurn(step)
		if !ok {
			continue
		}
		msg := llm.Message{Role: role, Content: text}
		if role == "assistant" {
			msg.ThoughtSignatures = signaturesFrom(step.ToolArgs)
		}
		out = append(out, msg)
		stepOf = append(stepOf, step.Seq)
	}
	return out, stepOf
}

// lastCheckpoint returns the most recent usable compaction checkpoint
// among steps, along with the Seq it retains from and its own Seq.
//
// A checkpoint with an empty summary or an unreadable marker is skipped
// rather than honoured: replaying nothing in place of the history it
// claims to cover would erase that stretch of the conversation
// outright, which is strictly worse than the redundant summarization
// that ignoring it costs.
func lastCheckpoint(steps []RunStep) (summary string, retainFrom, at int64, ok bool) {
	for i := len(steps) - 1; i >= 0; i-- {
		step := steps[i]
		if step.StepType != StepTypeSummary || strings.TrimSpace(step.Content) == "" {
			continue
		}
		cp, err := decodeCheckpoint(step.ToolArgs)
		if err != nil {
			continue
		}
		return step.Content, cp.RetainFromSeq, step.Seq, true
	}
	return "", 0, 0, false
}

// stepToTurn maps a RunStep onto an llm.Message turn. Returns
// (_, _, false) when the step type doesn't belong in LLM history.
//
// A correction is deliberately not replayed here: it belongs to the run
// that needed it (see runHistory), and an earlier run must read the way it
// did before corrections were stored.
//
// execute_js turns get re-fenced so the model recognises its own
// previous emission shape. execute_js_result turns get the "Execution
// result:" prefix the loop's run-time variant uses too.
func stepToTurn(step RunStep) (role, text string, ok bool) {
	switch step.StepType {
	case "user":
		return "user", step.Content, true
	case "response":
		return "assistant", step.Content, true
	case "execute_js":
		return "assistant", "```javascript\n" + step.Content + "\n```", true
	case "execute_js_result":
		return "user", executionResultPrefix + "\n" + step.Content, true
	default:
		return "", "", false
	}
}
