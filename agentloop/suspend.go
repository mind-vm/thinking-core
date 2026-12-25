package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/mind-vm/thinking-core/sandbox"
)

// A script that must wait for a person, or for an hour to pass, ends its Act
// with a suspend step instead of holding a goroutine. What it waited for is
// answered by a resume step, and the script is then run again from the top:
// every gated call before the one that waited is answered from
// Config.CallCache (see sandbox.CallCache), so nothing happens twice. Both
// steps live in the run's log, so a suspension survives a restart as long as
// the cache does.

// StepTypeSuspend records that a script stopped to wait. ToolArgs holds a
// suspendArgs. It is not a turn: neither the prompt nor an earlier run's
// replay shows it.
const StepTypeSuspend = "suspend"

// StepTypeResume records how a wait ended. ToolArgs holds a resumeArgs.
// Like a suspend step it is not a user step, so the run keeps its RunID.
const StepTypeResume = "resume"

// suspendArgs is the ToolArgs of a suspend step.
type suspendArgs struct {
	// Script is the Seq of the execute_js step that was suspended: a
	// resume names it, so an answer to an abandoned script cannot be applied
	// to a different one.
	Script     int64              `json:"script"`
	Suspension sandbox.Suspension `json:"suspension"`
}

// resumeArgs is the ToolArgs of a resume step.
type resumeArgs struct {
	Script int64           `json:"script"`
	Index  int             `json:"index"`
	Kind   ResumeKind      `json:"kind"`
	Value  json.RawMessage `json:"value,omitempty"`
	Reason string          `json:"reason,omitempty"`
	// AtMs is when the wait ended, as the loop's clock read it. The re-run's
	// virtual clock jumps to it, so a script that slept sees the time pass.
	AtMs int64 `json:"at_ms"`
}

// ResumeKind says how a suspension ended.
type ResumeKind string

const (
	// ResumeGranted answers a SuspendApproval: the call may run.
	ResumeGranted ResumeKind = "granted"
	// ResumeDenied answers a SuspendApproval: the call throws in the script,
	// carrying Resume.Reason.
	ResumeDenied ResumeKind = "denied"
	// ResumeAnswered answers a SuspendInput or a SuspendReview with
	// Resume.Value.
	ResumeAnswered ResumeKind = "answered"
	// ResumeWoke answers a SuspendSleep.
	ResumeWoke ResumeKind = "woke"
	// ResumeDelivered answers a SuspendEvent with Resume.Value, whatever the
	// host defined it to be.
	ResumeDelivered ResumeKind = "delivered"
)

// answers says which Kinds a Reason accepts, so a host cannot answer a
// sleep with an approval and have the script take it for something else.
func (k ResumeKind) answers(r sandbox.SuspendReason) bool {
	switch r {
	case sandbox.SuspendApproval:
		return k == ResumeGranted || k == ResumeDenied
	case sandbox.SuspendInput, sandbox.SuspendReview:
		return k == ResumeAnswered
	case sandbox.SuspendSleep:
		return k == ResumeWoke
	case sandbox.SuspendEvent:
		return k == ResumeDelivered
	}
	return false
}

// Resume is how a host ends a suspension. Call is the Suspension.Call it was
// given; only its Seq and Index are matched, not its Name, because a handler
// that authorizes on another function's behalf (Sandbox.Authorize)
// suspends under the caller's index and the authorized function's name.
type Resume struct {
	Call   sandbox.CallRef
	Kind   ResumeKind
	Value  json.RawMessage
	Reason string
}

// OutcomeSuspended: the run is open but waiting. Step again with
// StepRequest.Resume; a Step without one returns this again and ErrRunSuspended.
const OutcomeSuspended Outcome = 3

var (
	// ErrRunSuspended is returned by Step on a run that is waiting on a
	// suspension, and by Run when its Resolver cannot answer one. The run is
	// not failed: it is open, and StepRequest.Resume continues it.
	ErrRunSuspended = errors.New("agentloop: run is waiting on a suspension; continue with StepRequest.Resume")
	// ErrNotSuspended is returned for a Resume that matches no suspension of
	// the session's open run: the run is not waiting, was abandoned by a new
	// Message, or the resume names another script, call or kind.
	ErrNotSuspended = errors.New("agentloop: no suspension matches this resume")
	// ErrUnresolved is what a Resolver returns for a suspension it cannot
	// answer, so Run ends the run as suspended instead of failed.
	ErrUnresolved = errors.New("agentloop: resolver cannot answer this suspension")
)

// Resolver answers a suspension inside Run, for a host that can wait in the
// call (a terminal asking a person). Step never calls it: an engine answers
// through StepRequest.Resume when the answer arrives.
type Resolver func(ctx context.Context, s sandbox.Suspension) (Resume, error)

// ResolveSleep waits until a sleep's wake-up time, or until ctx ends. It is
// the Resolver a Run uses when Config.Resolver is nil, and a custom Resolver
// that handles only approvals and input delegates sleeps to it. It returns
// ErrUnresolved for any other reason.
func ResolveSleep(ctx context.Context, s sandbox.Suspension) (Resume, error) {
	if s.Reason != sandbox.SuspendSleep {
		return Resume{}, ErrUnresolved
	}
	var p sandbox.SleepPayload
	if err := json.Unmarshal(s.Payload, &p); err != nil {
		return Resume{}, fmt.Errorf("agentloop: unreadable sleep payload: %w", err)
	}
	if d := time.Until(p.Until); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			return Resume{}, context.Cause(ctx)
		}
	}
	return Resume{Call: s.Call, Kind: ResumeWoke}, nil
}

func (l *loop) resolve(ctx context.Context, s sandbox.Suspension) (Resume, error) {
	if l.cfg.Resolver != nil {
		return l.cfg.Resolver(ctx, s)
	}
	return ResolveSleep(ctx, s)
}

// checkResume says whether r answers the suspension the run is waiting on.
func checkResume(view runView, r Resume) error {
	s := view.suspended
	if s == nil {
		return fmt.Errorf("%w: the run is not waiting", ErrNotSuspended)
	}
	c := s.Suspension.Call
	switch {
	case r.Call.Seq != s.Script || r.Call.Index != c.Index:
		return fmt.Errorf("%w: the run waits at script %d, call %d", ErrNotSuspended, s.Script, c.Index)
	case !r.Kind.answers(s.Suspension.Reason):
		return fmt.Errorf("%w: a %s suspension is not answered by %q", ErrNotSuspended, s.Suspension.Reason, r.Kind)
	}
	return nil
}

// appendResume writes the resume step for the suspension the run waits on.
// Step and Run both end a wait here, so the two cannot drift apart.
func (l *loop) appendResume(ctx context.Context, env *runEnv, view runView, r Resume) error {
	if err := checkResume(view, r); err != nil {
		return err
	}
	args, err := json.Marshal(resumeArgs{
		Script: r.Call.Seq, Index: r.Call.Index, Kind: r.Kind, Value: r.Value, Reason: r.Reason,
		AtMs: l.cfg.Now().UnixMilli(),
	})
	if err != nil {
		return fmt.Errorf("agentloop: resume: %w", err)
	}
	content := describeResume(view.suspended.Suspension.Reason, r)
	args = l.redactToolArgs(args, func() any {
		return resumeArgs{Script: r.Call.Seq, Index: r.Call.Index, Kind: r.Kind, Value: json.RawMessage(redactedValue),
			Reason: "[redacted]", AtMs: l.cfg.Now().UnixMilli()}
	})
	if err := l.write(ctx, env, RunStep{StepType: StepTypeResume, Content: content, ToolArgs: args}); err != nil {
		return err
	}
	l.emit(env.req.OnEvent, RunEvent{Type: StepTypeResume, Content: content})
	return nil
}

func describeResume(reason sandbox.SuspendReason, r Resume) string {
	switch r.Kind {
	case ResumeGranted:
		return "approval granted"
	case ResumeDenied:
		if r.Reason != "" {
			return "approval denied: " + r.Reason
		}
		return "approval denied"
	case ResumeAnswered:
		return "answer received"
	case ResumeDelivered:
		// Never the Value. The stores treat a resume step's content as what
		// a person said (HumanTexts), so a delivered value, which can be a
		// child agent's output, would be laundered into trusted text. The
		// value travels in ToolArgs, where nothing reads it as human.
		return "event delivered"
	}
	return string(reason) + " ended"
}

// describeSuspension is the line a log reader sees; the payload has the data.
func describeSuspension(s *sandbox.Suspension) string {
	switch s.Reason {
	case sandbox.SuspendApproval, sandbox.SuspendReview:
		var p sandbox.ApprovalPayload
		if json.Unmarshal(s.Payload, &p) == nil && p.Question != "" {
			return "waiting for approval: " + p.Question
		}
		return "waiting for approval of " + s.Call.Name
	case sandbox.SuspendSleep:
		var p sandbox.SleepPayload
		if json.Unmarshal(s.Payload, &p) == nil && !p.Until.IsZero() {
			return "sleeping until " + p.Until.UTC().Format(time.RFC3339)
		}
		return "sleeping"
	case sandbox.SuspendInput:
		var p sandbox.InputRequestData
		if json.Unmarshal(s.Payload, &p) == nil && p.Message != "" {
			return "waiting for an answer: " + p.Message
		}
		return "waiting for an answer"
	case sandbox.SuspendEvent:
		// Log text only: the payload is the host's and may carry data.
		return "waiting for an event"
	}
	return "waiting: " + string(s.Reason)
}

// suspend ends an Act whose script stopped to wait. Nothing the script did
// is kept — not its logs, not its state, not the answer() it may have
// called — because it will run again in full and produce them then.
func (l *loop) suspend(ctx context.Context, env *runEnv, pending *RunStep, susp *sandbox.Suspension) (StepResult, error) {
	env.sb.TakeNotices()
	args, err := json.Marshal(suspendArgs{Script: pending.Seq, Suspension: *susp})
	if err != nil {
		return StepResult{Outcome: OutcomeContinue}, fmt.Errorf("agentloop: suspend: %w", err)
	}
	content := describeSuspension(susp)
	args = l.redactToolArgs(args, func() any {
		s := *susp
		s.Payload = json.RawMessage(redactedValue)
		return suspendArgs{Script: pending.Seq, Suspension: s}
	})
	if err := l.write(ctx, env, RunStep{StepType: StepTypeSuspend, Content: content, ToolArgs: args}); err != nil {
		return StepResult{Outcome: OutcomeContinue}, err
	}
	var payload any
	_ = json.Unmarshal(susp.Payload, &payload)
	l.emit(env.req.OnEvent, RunEvent{Type: StepTypeSuspend, Content: content, Args: map[string]any{
		"reason":  string(susp.Reason),
		"call":    map[string]any{"seq": susp.Call.Seq, "index": susp.Call.Index, "name": susp.Call.Name},
		"payload": payload,
	}})
	return StepResult{Outcome: OutcomeSuspended, Status: "suspended", Suspend: susp}, nil
}

// warnAbandoned says so when a new Message is about to leave a suspended run
// behind, and drops that run's cached calls: nothing can resume it now, and
// the Message's own run is a different script.
func (l *loop) warnAbandoned(ctx context.Context, env *runEnv, before []RunStep) {
	_, run, _, ok := splitRun(before)
	if !ok {
		return
	}
	v := viewRun(run)
	if v.closed || v.suspended == nil {
		return
	}
	l.emit(env.req.OnEvent, RunEvent{Type: "warning", Content: fmt.Sprintf(
		"the previous run is suspended (%s) and this message abandons it; it cannot be resumed afterwards",
		describeSuspension(&v.suspended.Suspension))})
	_ = l.cfg.CallCache.Forget(ctx, env.sess.ID, v.suspended.Script)
}

const redactedValue = `"[redacted]"`

// redactToolArgs applies Config.Redactor to a suspend or resume step's
// ToolArgs, the durable trace a person may review later. Approval questions,
// targets, ask() prompts and answers are free text that can hold a secret.
// Redaction works on the JSON bytes, so it is kept only if the result still
// parses; otherwise fallback gives the same step with its free-text fields
// replaced, never the raw value. The fields a resume is matched on (script
// Seq, call index, reason, kind) are numbers and fixed words, which a
// registered secret value does not match, so they survive either way.
func (l *loop) redactToolArgs(raw json.RawMessage, fallback func() any) json.RawMessage {
	out := l.cfg.Redactor.ApplyBytes(append([]byte(nil), raw...))
	if json.Valid(out) {
		return out
	}
	b, err := json.Marshal(fallback())
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return l.cfg.Redactor.ApplyBytes(b)
}
