package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// A script that needs something no goroutine can wait for — a person's yes
// that arrives tomorrow, a sleep of an hour — must not hold a goroutine, a
// connection and a runtime hostage until it does. Suspending stops the
// script at the call that needs the wait and hands the host a description of
// what is awaited. The script is not paused, it is abandoned: when the answer
// is in, the same code runs again from the top, and every gated call before
// the one that was waiting is replayed from the CallCache instead of being
// done again (see callcache.go). That makes a suspension cheap to store and
// safe across a restart, at the price that only finally blocks and unguarded
// globals run twice.

// SuspendReason says what a suspended script is waiting for.
type SuspendReason string

const (
	// SuspendApproval waits for a person to allow or refuse one call.
	SuspendApproval SuspendReason = "approval"
	// SuspendSleep waits for a point in time.
	SuspendSleep SuspendReason = "sleep"
	// SuspendInput waits for a person's answer to ask().
	SuspendInput SuspendReason = "input"
	// SuspendEvent waits for the host to deliver something (a child run's
	// output, a signal); its payload and its value are whatever the host
	// defines. It is a reason of its own, not SuspendInput reused, so that
	// nothing which answers a person's question (an input endpoint, a
	// scenario's ask answerer) mistakes a machine's wait for one.
	SuspendEvent SuspendReason = "event"
	// SuspendReview waits for a person to decide about something a handler
	// puts to them itself, and their answer is a value and not only a yes. Its
	// payload is an ApprovalPayload. It is not SuspendApproval, because that is
	// the gate's: a yes to it runs the call, and nothing else may.
	SuspendReview SuspendReason = "review"
)

// SuspendError is what a handler, an Approvals or an InputRequester returns
// to say "I cannot answer now, stop the script and ask the host to wait for
// me". The gate turns it into a Suspension; it never reaches the script.
type SuspendError struct {
	Reason SuspendReason
	// Payload is what the host needs to resolve the wait (the question, the
	// wake-up time). It must marshal to JSON: it is stored with the log.
	Payload any
}

func (e *SuspendError) Error() string { return fmt.Sprintf("suspend (%s)", e.Reason) }

// Suspend is the error a handler returns to suspend the script.
func Suspend(r SuspendReason, payload any) error {
	return &SuspendError{Reason: r, Payload: payload}
}

// CallRef names the call a script is suspended at. Seq and Index together are
// the key a resolution is matched to; Name only guards against resolving a
// different script's suspension.
type CallRef struct {
	Seq   int64  `json:"seq"`
	Index int    `json:"index"`
	Name  string `json:"name"`
}

// Suspension is why an execution ended without finishing. It is the error
// ExecuteTurnContext returns for a suspended script, with a nil state: the
// previous state stays, because the script will run again in full.
type Suspension struct {
	Reason  SuspendReason   `json:"reason"`
	Payload json.RawMessage `json:"payload"`
	Call    CallRef         `json:"call"`
}

func (s *Suspension) Error() string {
	return fmt.Sprintf("script suspended (%s) at %s", s.Reason, s.Call.Name)
}

// ApprovalPayload is what a suspended approval carries: enough for a host to
// put the question to a person without knowing the sandbox.
type ApprovalPayload struct {
	Func     string   `json:"func"`
	Class    string   `json:"class"`
	Question string   `json:"question"`
	Reason   string   `json:"reason"`
	Targets  []string `json:"targets"`
	// Args are the call's arguments as JSON, so an approver sees what would
	// run (a mail body is neither a question nor a target). Absent for a
	// Sensitive spec: its arguments may be the secret, and this payload is
	// stored in the log and shown to a person. Redaction of the stored step
	// is a second line of defence, not the first.
	Args json.RawMessage `json:"args,omitempty"`
}

// SleepPayload is what a suspended sleep carries. Until is absolute so a
// host that resumes after a restart waits only for what is left.
type SleepPayload struct {
	Ms    int64     `json:"ms"`
	Until time.Time `json:"until"`
}

// Resolution is how a suspension ended. A host passes the resolutions of
// every earlier suspension of the same script on its next execution, keyed by
// call Index, so the script gets through each one the way it did before.
type Resolution struct {
	// Kind is "granted" or "denied" (approval), "answered" (input), "woke" (sleep),
	// "delivered" (event).
	Kind string `json:"kind"`
	// Value is the answer to an input, or what an event delivered, as JSON.
	Value json.RawMessage `json:"value,omitempty"`
	// Reason accompanies a denial, so the script's error can say why.
	Reason string `json:"reason,omitempty"`
	// At is when the wait ended. The script's virtual clock jumps to it, so
	// a script that slept an hour sees an hour pass even though the re-run
	// took milliseconds.
	At time.Time `json:"at"`
}

// SetResolutions hands the next execution the outcomes of its earlier
// suspensions, keyed by the Index of the call each ended. They apply to that
// one execution only: a pooled sandbox must not carry them into the next
// script.
//
// A resolution of kind "granted" or "denied" answers the call's approval; any
// other answers its handler. A map holds one per index, so a host whose call
// can wait at both stages uses SetResolutionSets.
func (s *Sandbox) SetResolutions(m map[int]Resolution) {
	var app, handler map[int]Resolution
	for idx, r := range m {
		if isApprovalKind(r.Kind) {
			if app == nil {
				app = map[int]Resolution{}
			}
			app[idx] = r
		} else {
			if handler == nil {
				handler = map[int]Resolution{}
			}
			handler[idx] = r
		}
	}
	s.pendingApp, s.pendingRes = app, handler
}

// SetResolutionSets is SetResolutions with the two stages given apart:
// approvals answer the gate's approval of a call, handlers answer what its
// handler waited for. Call.Resolved sees only the second.
func (s *Sandbox) SetResolutionSets(approvals, handlers map[int]Resolution) {
	s.pendingApp, s.pendingRes = approvals, handlers
}

func isApprovalKind(k string) bool { return k == "granted" || k == "denied" }

// resolvedApproval is how this call's approval ended, when it is a re-run of
// one that waited for it.
func (c Call) resolvedApproval() (Resolution, bool) {
	if c.sb == nil {
		return Resolution{}, false
	}
	r, ok := c.sb.approvals[c.Index]
	return r, ok
}

// Resolved reports how the suspension of this call's handler ended, when it
// is a re-run of one that was suspended there. A person's answer to the
// call's approval is not it: that is the gate's, and one call can have both.
func (c Call) Resolved() (Resolution, bool) {
	if c.sb == nil {
		return Resolution{}, false
	}
	r, ok := c.sb.resolutions[c.Index]
	return r, ok
}

type suspendingApprovals struct{}

// SuspendingApprovals answers every approval request by suspending the
// script instead of blocking for a person. The host asks whoever it asks,
// whenever it can, and resumes with the answer.
func SuspendingApprovals() Approvals { return suspendingApprovals{} }

func (suspendingApprovals) RequestApproval(_ context.Context, c Call, question, reason string) (bool, error) {
	targets := c.Targets
	if targets == nil {
		targets = []string{}
	}
	p := ApprovalPayload{Func: c.Name, Class: c.Class.String(), Question: question, Reason: reason, Targets: targets}
	if !c.Sensitive && len(c.Args) > 0 {
		// An argument with no JSON form (a function) drops the field rather
		// than the approval: the question still stands on its own.
		if b, err := json.Marshal(c.Args); err == nil {
			p.Args = b
		}
	}
	return false, Suspend(SuspendApproval, p)
}

type suspendForInput struct{}

// SuspendForInput is an InputRequester that suspends the script instead of
// blocking for an answer, for ask() on a host that cannot wait in-process.
func SuspendForInput() InputRequester { return suspendForInput{} }

func (suspendForInput) Request(req InputRequestData) (any, error) {
	return nil, Suspend(SuspendInput, req)
}

// errHalted is what the gate's internal steps return once the script has been
// stopped, so the caller unwinds without treating it as a failure to report.
var errHalted = errors.New("sandbox: script halted")

// halted reports whether the running script has been told to stop for good.
func (s *Sandbox) halted() bool { return s.suspension != nil || s.fatal != nil }

// halt stops the script at the call c. The suspension goes in a field and the
// interrupt carries it only as a signal: three things interrupt the runtime
// (this, the exec timeout, the context) and a later one overwrites the
// value, so the field is the truth and the interrupt value is never read.
// goja checks the flag before every instruction and the resulting panic is
// not catchable, so neither catch nor finally of the script runs.
func (s *Sandbox) halt(c Call, se *SuspendError) {
	if s.halted() {
		return
	}
	payload, err := json.Marshal(se.Payload)
	if err != nil {
		payload = []byte("null")
	}
	s.suspension = &Suspension{
		Reason:  se.Reason,
		Payload: payload,
		Call:    CallRef{Seq: c.Session.Seq, Index: c.Index, Name: c.Name},
	}
	s.runtime.Interrupt(s.suspension)
}

// haltFatal stops the script with an error it cannot catch. It is for the one
// failure a script must not be allowed to carry on past: a side effect that
// happened and could not be written down.
func (s *Sandbox) haltFatal(err error) {
	if s.halted() {
		return
	}
	s.fatal = err
	s.runtime.Interrupt(err)
}

// settleHalt turns a halted run into the error ExecuteTurnContext returns,
// or nil when the script was not halted. The exec clock is stopped before the
// interrupt is cleared: its timer may be firing at this very moment, and a
// late Interrupt after the clear would poison the next script on a pooled
// sandbox.
func (s *Sandbox) settleHalt() error {
	if !s.halted() {
		return nil
	}
	if s.clock != nil {
		s.clock.stop()
	}
	s.runtime.ClearInterrupt()
	if s.fatal != nil {
		return s.fatal
	}
	return s.suspension
}

// advanceClock moves the deterministic clock forward to t, never back. It is
// how a script that waited sees the wait: Resolution.At on a re-run, the
// milliseconds of an inline sleep. Without a pinned clock it does nothing,
// because the real one already moved.
func (s *Sandbox) advanceClock(t time.Time) {
	if !s.detActive {
		return
	}
	if cur := s.clockBase.Add(time.Duration(s.detTicks) * time.Millisecond); t.After(cur) {
		s.clockBase, s.detTicks = t, 0
	}
}

// virtualNow is the pinned clock's current reading without consuming a tick.
func (s *Sandbox) virtualNow() time.Time {
	if !s.detActive {
		return time.Now()
	}
	return s.clockBase.Add(time.Duration(s.detTicks) * time.Millisecond)
}

// beginRun and endRun bracket one execution's suspend state: the resolutions
// the host gave it, and what halted it. Both are per execution because a
// sandbox is pooled and a leftover would apply to somebody else's script.
func (s *Sandbox) beginRun() {
	s.suspension, s.fatal = nil, nil
	s.resolutions, s.pendingRes = s.pendingRes, nil
	s.approvals, s.pendingApp = s.pendingApp, nil
}

func (s *Sandbox) endRun() { s.resolutions, s.approvals = nil, nil }
