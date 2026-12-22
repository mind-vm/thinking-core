package agentloop

import (
	"encoding/json"
	"strings"

	"github.com/mind-vm/thinking-core/llm"
)

// Everything a run needs to continue is derived from its steps by the pure
// functions in this file. Nothing here reads a store, a clock or a closure:
// the same steps give the same counters and the same prompt in any process,
// which is what lets a different worker resume a run after a crash, and what
// the golden prompt test pins.

// StepTypeCorrection is a user-visible turn the loop injected itself: a
// retry after an empty reply, a reply with no script, or a reply that
// copied the stale-script placeholder. These were once appended to an
// in-memory history only, so a resumed run could not see them and the
// retry counters died with the process.
//
// A correction is replayed within its own run and never into a later one,
// so the next run's prompt is the same as it was before corrections were
// stored. ToolArgs holds a correctionArgs.
const StepTypeCorrection = "correction"

// Kinds of correction, as stored in ToolArgs. Kept apart because they are
// bounded by different budgets (maxEmptyRetries, maxProseRetries).
const (
	correctionEmpty     = "empty"
	correctionNoScript  = "no_script"
	correctionStaleCode = "stale_code"
	correctionProse     = "prose_check"
)

// kindProgram marks a run whose script the host supplied (StepRequest.Script).
// It is stamped on the run's user and execute_js steps, so a run that lost
// its script to a crash is still known to be a program and never handed to
// the model.
const kindProgram = "program"

// noTextArrived stands in for the assistant turn of an empty reply that
// still used output tokens, so the model is told what it "said".
const noTextArrived = "(no text arrived)"

// assistantTurnArgs is the ToolArgs of an execute_js or correction step.
// Reply is the model's full reply, not only its script: the prompt replays
// the prose and data blocks around the fence, and Act needs the blocks.
// Keeping the key `thought_signatures` keeps signaturesFrom working on it.
type assistantTurnArgs struct {
	ThoughtSignatures []string `json:"thought_signatures,omitempty"`
	Reply             string   `json:"reply,omitempty"`
	// AdaptedFrom is the reply as the model sent it, when Config.ReplyAdapter
	// rewrote it into Reply. It is evidence for a trace and never reaches a
	// prompt: replaying it would show the model its own markup as a turn
	// that worked.
	AdaptedFrom string      `json:"adapted_from,omitempty"`
	CallTokens  *CallTokens `json:"call_tokens,omitempty"`
	Kind        string      `json:"kind,omitempty"`
	// Script is a program run's script, on its user step only.
	Script string `json:"script,omitempty"`
	// ClockMs and Seed pin what the script's Date and Math.random read, so
	// running the stored step again (its result was lost) sees the same
	// values. They are written on execute_js steps only, and never reach the
	// prompt: they are not part of the reply. A step from before they
	// existed has neither; see replayDeterminism.
	ClockMs int64  `json:"clock_ms,omitempty"`
	Seed    uint64 `json:"seed,omitempty"`
}

// isProgram reports whether the run was started with a host-supplied script.
func isProgram(run []RunStep) bool {
	for i := range run {
		if (run[i].StepType == "user" || run[i].StepType == "execute_js") && decodeTurnArgs(run[i].ToolArgs).Kind == kindProgram {
			return true
		}
	}
	return false
}

// programScript is the script a program run was started with, kept on its
// user step so that a run whose script step never got stored can be completed
// from the log alone.
func programScript(run []RunStep) (string, bool) {
	for i := range run {
		if run[i].StepType == "user" {
			a := decodeTurnArgs(run[i].ToolArgs)
			return a.Script, a.Kind == kindProgram && a.Script != ""
		}
	}
	return "", false
}

// resultArgs is the ToolArgs of an execute_js_result step: the two facts
// about a result that counters are derived from but its Content cannot
// carry reliably.
type resultArgs struct {
	Error           string `json:"error,omitempty"`
	AnswerCorrected bool   `json:"answer_corrected,omitempty"`
	// CheckIn is what Config.CheckIn had to say after this script. It is kept
	// beside the result and not in it, because it has to reach the model as a
	// turn of its own (see runHistory).
	CheckIn string `json:"check_in,omitempty"`
}

func decodeTurnArgs(raw json.RawMessage) assistantTurnArgs {
	var a assistantTurnArgs
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &a) // an unreadable row degrades to "no reply", handled by callers
	}
	return a
}

func decodeResultArgs(raw json.RawMessage) resultArgs {
	var a resultArgs
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &a)
	}
	return a
}

// splitRun separates the steps before the latest run from the latest run's
// own steps. The run is whatever shares the RunID of the last user step.
//
// ok is false when there is no run to speak of: no user step in the loaded
// steps, or a user step from before RunID existed. Such a step counts as a
// closed run — resuming something that cannot name its own steps would mean
// guessing where it ends.
func splitRun(steps []RunStep) (prior, run []RunStep, runID string, ok bool) {
	u := -1
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].StepType == "user" {
			u = i
			break
		}
	}
	if u < 0 || steps[u].RunID == "" {
		return steps, nil, "", false
	}
	runID = steps[u].RunID
	for _, s := range steps[u:] {
		if s.RunID == runID {
			run = append(run, s)
		}
	}
	return steps[:u], run, runID, true
}

// ranScript reports whether a script of the run has a result.
func ranScript(run []RunStep) bool {
	for _, s := range run {
		if s.StepType == "execute_js_result" {
			return true
		}
	}
	return false
}

// hasUserStep distinguishes "nothing to continue" from "the run's start was
// not loaded" when splitRun reports !ok.
func hasUserStep(steps []RunStep) bool {
	for _, s := range steps {
		if s.StepType == "user" {
			return true
		}
	}
	return false
}

// runView is everything the loop used to keep in variables, read off a
// run's steps.
type runView struct {
	// iter counts LLM turns that did not end the run: every script and every
	// correction. It is what MaxIterations bounds.
	iter int
	// emptyRetries and proseRetries are spent against maxEmptyRetries and
	// maxProseRetries.
	emptyRetries int
	proseRetries int
	// answerCorrections is how many times AnswerCheck sent the run back.
	answerCorrections int
	// lastError is the clean error of the most recent script result, empty
	// after a success. It drives the "same error as before" notice.
	lastError string
	// pending is the script written but not yet run, nil when the next phase
	// is to think. A script that suspended is still pending: it runs again
	// once the wait is answered.
	pending *RunStep
	// suspended is the wait the pending script is stopped at, nil when it is
	// not waiting.
	suspended *suspendArgs
	// resolutions are how the pending script's earlier waits ended, by the
	// index of the call each stopped at. The re-run needs all of them to get
	// past every one.
	resolutions map[int]resumeArgs
	// approvals are the waits that were a person's yes or no, kept apart from
	// resolutions because one call can wait twice at one index: first for
	// approval, then, in its handler, for an event. One map would let the
	// second answer erase the first and the gate would ask again.
	approvals map[int]resumeArgs
	// closed means the run holds a response or an error step.
	closed bool
}

func viewRun(run []RunStep) runView {
	var v runView
	for i := range run {
		s := run[i]
		switch s.StepType {
		case "execute_js":
			v.iter++
			v.pending, v.suspended, v.resolutions, v.approvals = &run[i], nil, nil, nil
		case StepTypeSuspend:
			var a suspendArgs
			if json.Unmarshal(s.ToolArgs, &a) == nil && v.pending != nil {
				v.suspended = &a
			}
		case StepTypeResume:
			var a resumeArgs
			if json.Unmarshal(s.ToolArgs, &a) == nil && v.suspended != nil {
				set := &v.resolutions
				if a.Kind == ResumeGranted || a.Kind == ResumeDenied {
					set = &v.approvals
				}
				if *set == nil {
					*set = map[int]resumeArgs{}
				}
				(*set)[a.Index] = a
				v.suspended = nil
			}
		case StepTypeCorrection:
			v.iter++
			v.pending, v.suspended, v.resolutions, v.approvals = nil, nil, nil, nil
			switch decodeTurnArgs(s.ToolArgs).Kind {
			case correctionEmpty:
				v.emptyRetries++
			case correctionNoScript, correctionStaleCode:
				v.proseRetries++
			case correctionProse:
				v.answerCorrections++
			}
		case "execute_js_result":
			a := decodeResultArgs(s.ToolArgs)
			v.lastError = a.Error
			if a.AnswerCorrected {
				v.answerCorrections++
			}
			v.pending, v.suspended, v.resolutions, v.approvals = nil, nil, nil, nil
		case "response", "error":
			v.closed = true
			v.pending, v.suspended, v.resolutions, v.approvals = nil, nil, nil, nil
		}
	}
	return v
}

// runHistory is the model's view of the run so far: its user turn, every
// script reply with the result that answered it, and the corrections. It
// replays the raw reply rather than re-fencing the script, because the
// model wrote prose and data blocks around the fence and must see them
// again; stepToTurn, used for earlier runs, only keeps the script.
func runHistory(run []RunStep) []llm.Message {
	var out []llm.Message
	for _, s := range run {
		switch s.StepType {
		case "user":
			out = append(out, llm.Message{Role: "user", Content: s.Content})
		case "execute_js":
			a := decodeTurnArgs(s.ToolArgs)
			reply := a.Reply
			if reply == "" {
				// A row written without its reply: the script is the best
				// reconstruction there is.
				reply = fenceScript(s.Content)
			}
			out = append(out, llm.Message{Role: "assistant", Content: reply, ThoughtSignatures: a.ThoughtSignatures})
		case "execute_js_result":
			content := s.Content
			if strings.TrimSpace(content) == "" {
				content = silentResult
			}
			out = append(out, llm.Message{Role: "user", Content: executionResultPrefix + "\n" + content})
			if note := decodeResultArgs(s.ToolArgs).CheckIn; note != "" {
				out = append(out, llm.Message{Role: "user", Content: note})
			}
		case StepTypeCorrection:
			a := decodeTurnArgs(s.ToolArgs)
			// A silent retry (a reply of no tokens at all) leaves nothing to
			// show: resending the same prompt is the correction.
			if a.Reply == "" {
				continue
			}
			out = append(out,
				llm.Message{Role: "assistant", Content: a.Reply, ThoughtSignatures: a.ThoughtSignatures},
				llm.Message{Role: "user", Content: s.Content},
			)
		}
	}
	return out
}
