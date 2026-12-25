package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
)

// action is what the worker does with the phase a Step just ran.
type action int

const (
	// actCommit keeps the phase: its steps, state and calls reach the database.
	actCommit action = iota + 1
	// actStatusOnly changes the agent's status but drops the phase. The
	// phase is not kept because what it wrote is either already stored (a
	// repair) or must not be (a call that spent budget and produced nothing).
	actStatusOnly
	// actRetry drops the phase and hands Err to River, which retries with
	// backoff.
	actRetry
	// actSnooze drops the phase and puts the job back at once, without an
	// attempt: the process is shutting down, not failing.
	actSnooze
	// actStop drops the phase and ends the job: the agent was killed, and
	// whatever it was doing no longer counts.
	actStop
	// actClearResume forgets a pending resume that matches no suspension.
	actClearResume
)

// classifyInput is everything classify reads, so that the table test needs no
// database and no loop.
type classifyInput struct {
	Res agentloop.StepResult
	Err error
	// Cause is context.Cause of the work context, nil while it is live. It
	// is how a kill (errKilled) is told apart from a shutdown.
	Cause error
	// Attempt and MaxAttempts are River's, so the last attempt can fail the
	// agent instead of retrying forever.
	Attempt, MaxAttempts int
	// InboxPending is true when a message is waiting to start the next run.
	InboxPending bool
}

type verdict struct {
	Action     action
	Status     Status
	Reason     string
	Failure    string
	Suspension *sandbox.Suspension
	WakeAt     time.Time
	// Continue says the next phase may run in this job.
	Continue bool
	// Err is what River gets for actRetry.
	Err error
}

// classify maps the result of one Step onto the outcome table of the design.
// The order matters: a cancelled context beats everything the loop says about
// it, because the loop reports a cancellation as a failed run.
func classify(in classifyInput) verdict {
	res, err := in.Res, in.Err

	if in.Cause != nil && err != nil {
		switch {
		case errors.Is(in.Cause, errKilled):
			return verdict{Action: actStop}
		case errors.Is(in.Cause, context.DeadlineExceeded):
			return verdict{Action: actRetry, Err: err}
		default:
			return verdict{Action: actSnooze}
		}
	}

	if errors.Is(err, errBoundTwice) {
		return failAtOnce(err)
	}
	switch {
	case errors.Is(err, agentloop.ErrRunSuspended):
		// Nothing was written: the run is already stopped, and the agent's
		// row disagrees with it. Believe the log.
		if v, ok := suspended(res.Suspend); ok {
			v.Action = actStatusOnly
			return v
		}
		return failAtOnce(fmt.Errorf("workflow: run is suspended but its suspension cannot be interpreted: %w", err))
	case errors.Is(err, agentloop.ErrNoOpenRun):
		return verdict{Action: actStatusOnly, Status: StatusCompleted}
	case errors.Is(err, agentloop.ErrNotSuspended):
		return verdict{Action: actClearResume, Status: StatusRunning, Continue: true}
	}

	if err == nil {
		switch res.Outcome {
		case agentloop.OutcomeContinue:
			return verdict{Action: actCommit, Status: StatusRunning, Continue: true}
		case agentloop.OutcomeAnswered:
			if in.InboxPending {
				return verdict{Action: actCommit, Status: StatusRunning, Continue: true}
			}
			return verdict{Action: actCommit, Status: StatusCompleted}
		case agentloop.OutcomeSuspended:
			if v, ok := suspended(res.Suspend); ok {
				v.Action = actCommit
				return v
			}
			return failAtOnce(errors.New("workflow: step suspended without a suspension the engine can interpret (unknown reason, or a sleep with no wake-up time)"))
		}
		return verdict{Action: actRetry, Err: fmt.Errorf("workflow: step ended with outcome %d and no error", res.Outcome)}
	}

	if res.Outcome != agentloop.OutcomeFailed {
		if errors.Is(err, context.DeadlineExceeded) {
			// The phase timeout, as the loop really reports it: the expired
			// context makes the loop's own write of its error step fail, so
			// the run does not end as Failed/ErrRunTimeout but as a store
			// error that wraps the deadline. Our work context is alive (see
			// above), so the deadline is the phase's.
			if in.Attempt < in.MaxAttempts {
				return verdict{Action: actRetry, Err: err}
			}
			return verdict{Action: actStatusOnly, Status: StatusFailed, Failure: failureText(err)}
		}
		// The store or the sandbox builder failed; the phase is derived from
		// the log, so doing it again is safe.
		return verdict{Action: actRetry, Err: err}
	}
	switch {
	case res.Status == "max_iterations":
		return verdict{Action: actCommit, Status: StatusPaused, Reason: ReasonMaxIterations}
	case errors.Is(err, ErrPricingUnreadable):
		return verdict{Action: actStatusOnly, Status: StatusPaused, Reason: ReasonPricing}
	case errors.Is(err, ErrBudgetExhausted):
		return verdict{Action: actStatusOnly, Status: StatusPaused, Reason: ReasonBudget}
	case isTransient(err):
		if in.Attempt < in.MaxAttempts {
			return verdict{Action: actRetry, Err: err}
		}
	}
	return verdict{Action: actCommit, Status: StatusFailed, Failure: failureText(err)}
}

// failAtOnce is for what retrying cannot change: the same log gives the same
// suspension, so five attempts would only run the same script five times.
func failAtOnce(err error) verdict {
	return verdict{Action: actStatusOnly, Status: StatusFailed, Failure: failureText(err)}
}

func isTransient(err error) bool {
	var t *TransientLLMError
	return errors.As(err, &t) || errors.Is(err, agentloop.ErrRunTimeout)
}

// suspended derives the agent's status from a suspension.
func suspended(s *sandbox.Suspension) (verdict, bool) {
	if s == nil {
		return verdict{}, false
	}
	v := verdict{Suspension: s}
	switch s.Reason {
	case sandbox.SuspendApproval, sandbox.SuspendReview:
		v.Status, v.Reason = StatusWaiting, ReasonApproval
	case sandbox.SuspendInput:
		v.Status, v.Reason = StatusWaiting, ReasonInput
	case sandbox.SuspendEvent:
		v.Status, v.Reason = StatusWaiting, eventReason(s)
	case sandbox.SuspendSleep:
		var p sandbox.SleepPayload
		if err := json.Unmarshal(s.Payload, &p); err != nil || p.Until.IsZero() {
			// Without a wake-up time there is nothing to schedule, and
			// sleeping forever would be worse than trying again.
			return verdict{}, false
		}
		v.Status, v.WakeAt = StatusSleeping, p.Until
	default:
		return verdict{}, false
	}
	return v, true
}

// libFrame is a goja frame inside the workflow library, inline ("at f
// (workflow:lib:71:12(29))" or "at workflow:lib:32:19(25)") or alone on a line.
// The core's own stripping knows only <eval> and native frames, and the
// library runs under a name so that its frames stay out of call sites; the
// price is that a script error reads "... got \"bogus\" at workflow:lib:32:19",
// which is the library's line numbers in an instance's failure, its status
// event and the webhook. A person cannot act on them.
var (
	libFrameInline = regexp.MustCompile(` at (?:\S+ \(workflow:lib:\d+:\d+(?:\(\d+\))?\)|workflow:lib:\d+:\d+(?:\(\d+\))?)`)
	libFrameLine   = regexp.MustCompile(`^\s*at (?:\S+ \(workflow:lib:[^)]*\(\d+\)\)|workflow:lib:\d+:\d+(?:\(\d+\))?)\s*$`)
)

// failureText is the one place a script error becomes the text an instance,
// its status event, a webhook and a simulation report carry; every failing
// verdict comes through here.
func failureText(err error) string {
	var kept []string
	for _, line := range strings.Split(err.Error(), "\n") {
		if libFrameLine.MatchString(line) {
			continue
		}
		if loc := libFrameInline.FindStringIndex(line); loc != nil {
			line = strings.TrimRight(line[:loc[0]], " \t")
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}
