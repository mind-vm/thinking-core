package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
)

func susp(r sandbox.SuspendReason, payload any) *sandbox.Suspension {
	b, _ := json.Marshal(payload)
	return &sandbox.Suspension{Reason: r, Payload: b, Call: sandbox.CallRef{Seq: 7, Index: 1, Name: "f"}}
}

// errAny stands for an error whose wording the table does not pin down.
var errAny = errors.New("any error")

// The table is the outcome table of the design, one row per line: what a
// Step result means for the database (commit it, change only the status, or
// drop it) and for River (done, retry, snooze).
func TestClassify(t *testing.T) {
	until := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	transient := &TransientLLMError{Err: errors.New("500")}
	llmErr := fmt.Errorf("agentloop: llm: %w", transient)

	cases := []struct {
		name string
		in   classifyInput
		want verdict
	}{
		{"continue",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeContinue}},
			verdict{Action: actCommit, Status: StatusRunning, Continue: true}},
		{"answered",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeAnswered, Status: "completed"}},
			verdict{Action: actCommit, Status: StatusCompleted}},
		{"answered with a message waiting",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeAnswered, Status: "completed"}, InboxPending: true},
			verdict{Action: actCommit, Status: StatusRunning, Continue: true}},
		{"suspended for approval",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeSuspended, Suspend: susp(sandbox.SuspendApproval, nil)}},
			verdict{Action: actCommit, Status: StatusWaiting, Reason: ReasonApproval, Suspension: susp(sandbox.SuspendApproval, nil)}},
		{"suspended for input",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeSuspended, Suspend: susp(sandbox.SuspendInput, nil)}},
			verdict{Action: actCommit, Status: StatusWaiting, Reason: ReasonInput, Suspension: susp(sandbox.SuspendInput, nil)}},
		{"suspended for sleep",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeSuspended, Suspend: susp(sandbox.SuspendSleep, sandbox.SleepPayload{Ms: 5, Until: until})}},
			verdict{Action: actCommit, Status: StatusSleeping, WakeAt: until, Suspension: susp(sandbox.SuspendSleep, sandbox.SleepPayload{Ms: 5, Until: until})}},
		{"sleep with an unreadable payload cannot be scheduled",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeSuspended, Suspend: &sandbox.Suspension{Reason: sandbox.SuspendSleep, Payload: json.RawMessage(`{`)}}},
			verdict{Action: actStatusOnly, Status: StatusFailed, Failure: "x"}},
		{"suspended outcome without a suspension is an engine fault",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeSuspended}},
			verdict{Action: actStatusOnly, Status: StatusFailed, Failure: "x"}},
		{"run already suspended repairs the status",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeSuspended, Suspend: susp(sandbox.SuspendApproval, nil)}, Err: agentloop.ErrRunSuspended},
			verdict{Action: actStatusOnly, Status: StatusWaiting, Reason: ReasonApproval, Suspension: susp(sandbox.SuspendApproval, nil)}},
		{"run already suspended on a sleep repairs to sleeping",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeSuspended, Suspend: susp(sandbox.SuspendSleep, sandbox.SleepPayload{Until: until})}, Err: agentloop.ErrRunSuspended},
			verdict{Action: actStatusOnly, Status: StatusSleeping, WakeAt: until, Suspension: susp(sandbox.SuspendSleep, sandbox.SleepPayload{Until: until})}},
		{"no open run and nothing in the inbox completes",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeContinue}, Err: agentloop.ErrNoOpenRun},
			verdict{Action: actStatusOnly, Status: StatusCompleted}},
		{"max iterations pauses and keeps the error step",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeFailed, Status: "max_iterations"}, Err: errors.New("agentloop: agent exceeded max iterations (3) without emitting DONE")},
			verdict{Action: actCommit, Status: StatusPaused, Reason: ReasonMaxIterations}},
		{"budget exhausted pauses without keeping the phase",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeFailed, Status: "error"}, Err: fmt.Errorf("agentloop: llm: %w", ErrBudgetExhausted)},
			verdict{Action: actStatusOnly, Status: StatusPaused, Reason: ReasonBudget}},
		{"transient model error is retried",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeFailed, Status: "error"}, Err: llmErr, Attempt: 1, MaxAttempts: 5},
			verdict{Action: actRetry, Err: llmErr}},
		{"transient model error on the last attempt fails the agent",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeFailed, Status: "error"}, Err: llmErr, Attempt: 5, MaxAttempts: 5},
			verdict{Action: actCommit, Status: StatusFailed, Failure: llmErr.Error()}},
		{"run timeout is retried",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeFailed, Status: "error"}, Err: agentloop.ErrRunTimeout, Attempt: 2, MaxAttempts: 5},
			verdict{Action: actRetry, Err: agentloop.ErrRunTimeout}},
		{"run timeout on the last attempt fails the agent",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeFailed, Status: "error"}, Err: agentloop.ErrRunTimeout, Attempt: 5, MaxAttempts: 5},
			verdict{Action: actCommit, Status: StatusFailed, Failure: agentloop.ErrRunTimeout.Error()}},
		{"killed while running is dropped and the job ends",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeFailed, Status: "error"}, Err: context.Canceled, Cause: errKilled},
			verdict{Action: actStop}},
		{"shutdown is dropped and the job goes back at once",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeFailed, Status: "error"}, Err: context.Canceled, Cause: context.Canceled},
			verdict{Action: actSnooze}},
		{"job timeout counts as an attempt",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeFailed, Status: "error"}, Err: context.DeadlineExceeded, Cause: context.DeadlineExceeded, Attempt: 1, MaxAttempts: 5},
			verdict{Action: actRetry, Err: context.DeadlineExceeded}},
		{"empty response fails the agent",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeFailed, Status: "error"}, Err: agentloop.ErrEmptyResponse, Attempt: 1, MaxAttempts: 5},
			verdict{Action: actCommit, Status: StatusFailed, Failure: agentloop.ErrEmptyResponse.Error()}},
		{"no script fails the agent",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeFailed, Status: "error"}, Err: agentloop.ErrNoScript, Attempt: 1, MaxAttempts: 5},
			verdict{Action: actCommit, Status: StatusFailed, Failure: agentloop.ErrNoScript.Error()}},
		{"infrastructure error is dropped and retried",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeContinue}, Err: errors.New("agentloop: load steps: connection reset")},
			verdict{Action: actRetry, Err: errors.New("agentloop: load steps: connection reset")}},
		{"a resume nobody is waiting for is cleared",
			classifyInput{Res: agentloop.StepResult{Outcome: agentloop.OutcomeContinue}, Err: fmt.Errorf("%w: the run is not waiting", agentloop.ErrNotSuspended)},
			verdict{Action: actClearResume, Status: StatusRunning, Continue: true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := classify(c.in)
			if got.Action != c.want.Action || got.Status != c.want.Status || got.Reason != c.want.Reason ||
				got.Continue != c.want.Continue || !got.WakeAt.Equal(c.want.WakeAt) || (got.Failure == "") != (c.want.Failure == "") ||
				(c.want.Failure != "" && c.want.Failure != "x" && got.Failure != c.want.Failure) {
				t.Fatalf("classify =\n  %+v\nwant\n  %+v", got, c.want)
			}
			if (got.Suspension == nil) != (c.want.Suspension == nil) ||
				(got.Suspension != nil && (got.Suspension.Reason != c.want.Suspension.Reason || string(got.Suspension.Payload) != string(c.want.Suspension.Payload))) {
				t.Fatalf("suspension = %+v, want %+v", got.Suspension, c.want.Suspension)
			}
			if (got.Err == nil) != (c.want.Err == nil) || (got.Err != nil && c.want.Err != errAny && got.Err.Error() != c.want.Err.Error()) {
				t.Fatalf("err = %v, want %v", got.Err, c.want.Err)
			}
		})
	}
}

// The real loop does not report a phase timeout as OutcomeFailed with
// ErrRunTimeout when it hits during Think: the expired context makes the
// error step's own write fail, so the loop reports an infrastructure error
// that merely wraps context.DeadlineExceeded.
func TestClassifyTimeoutSeenAsInfrastructureError(t *testing.T) {
	err := fmt.Errorf("agentloop: persist step: pgstore: allocate seq: %w", context.DeadlineExceeded)
	res := agentloop.StepResult{Outcome: agentloop.OutcomeContinue}

	if v := classify(classifyInput{Res: res, Err: err, Attempt: 1, MaxAttempts: 5}); v.Action != actRetry {
		t.Fatalf("early attempt: %+v, want a retry", v)
	}
	v := classify(classifyInput{Res: res, Err: err, Attempt: 5, MaxAttempts: 5})
	if v.Action != actStatusOnly || v.Status != StatusFailed || v.Failure == "" {
		t.Fatalf("last attempt: %+v, want the agent failed without keeping the phase", v)
	}
}

// What can never succeed is not retried.
func TestClassifyUninterpretableSuspensionFailsAtOnce(t *testing.T) {
	for name, in := range map[string]classifyInput{
		"no suspension": {Res: agentloop.StepResult{Outcome: agentloop.OutcomeSuspended}},
		"zero until": {Res: agentloop.StepResult{Outcome: agentloop.OutcomeSuspended,
			Suspend: susp(sandbox.SuspendSleep, sandbox.SleepPayload{})}},
		"already suspended, unreadable": {Res: agentloop.StepResult{Outcome: agentloop.OutcomeSuspended}, Err: agentloop.ErrRunSuspended},
	} {
		in.Attempt, in.MaxAttempts = 1, 5
		if v := classify(in); v.Action != actStatusOnly || v.Status != StatusFailed || v.Failure == "" {
			t.Errorf("%s: %+v, want failed at once", name, v)
		}
	}
}
