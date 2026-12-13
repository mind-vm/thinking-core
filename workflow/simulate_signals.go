package workflow

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// simSignal is one signal of the scenario as the run sees it. at is its
// arrival, measured from the run's start, the unit the report uses too.
type simSignal struct {
	name    string
	payload json.RawMessage
	at      time.Duration

	consumed   bool
	consumedAt time.Duration
	seq, index int
}

// newSimSignals reads the scenario's signals. The payload is normalised as the
// engine does at its door, so a simulated script sees the bytes a real one
// would, and a payload the engine would refuse is refused here.
func newSimSignals(sc *scenario.Scenario) ([]*simSignal, error) {
	out := make([]*simSignal, 0, len(sc.Signals))
	for i, g := range sc.Signals {
		at, err := g.Arrival()
		if err != nil {
			return nil, fmt.Errorf("signals[%d].at: %w", i, err)
		}
		payload, err := normalizeSignalPayload(g.Payload)
		if err != nil {
			return nil, fmt.Errorf("signals[%d].payload: %w", i, err)
		}
		out = append(out, &simSignal{name: g.Name, payload: payload, at: at})
	}
	return out, nil
}

// resolveSignal answers a signal() the way the engine does: the oldest
// signal of the name that nothing has taken, if there is one. The engine takes
// the oldest by id, which is the order they were sent; here that is arrival,
// and the scenario's list order among signals that arrive together.
//
// One that has arrived by the time the call waits is taken at once and the
// clock stays. One that arrives later is waited for, the clock moving to its
// arrival, unless the call's timeout ends first: then the clock moves to the
// end of the timeout and the script gets a timeout, and the signal stays
// untaken for a later call. A signal arriving at the very instant the timeout
// ends wins: the engine's deadline job only fires when nothing was taken, and a
// delivery at that instant is the one the commit sees first.
//
// With nothing to take and no timeout the run ends waiting, as the engine's
// instance would wait.
func (r *simRun) resolveSignal(s *sandbox.Suspension) (*agentloop.Resume, *driveOut) {
	var p waitPayload
	if err := json.Unmarshal(s.Payload, &p); err != nil {
		return nil, &driveOut{status: scenario.StatusError, failure: fmt.Sprintf("the run stopped at a signal wait the simulator cannot read: %v", err)}
	}
	start := r.sc.StartTime()
	now := r.clock.Now().Sub(start)
	var pick *simSignal
	for _, g := range r.sigs {
		// Strictly earlier, so the first listed wins a tie.
		if !g.consumed && g.name == p.Signal && (pick == nil || g.at < pick.at) {
			pick = g
		}
	}
	timeout := time.Duration(p.TimeoutMs) * time.Millisecond
	switch {
	case pick != nil && (timeout == 0 || pick.at <= now+timeout):
		at := max(now, pick.at)
		r.clock.Set(start.Add(at))
		pick.consumed, pick.consumedAt, pick.seq, pick.index = true, at, int(s.Call.Seq), s.Call.Index
		return r.signalResume(s, signalValue(pick.payload, false)), nil
	case timeout > 0:
		r.clock.Set(start.Add(now + timeout))
		return r.signalResume(s, signalValue(nil, true)), nil
	default:
		return nil, &driveOut{status: scenario.StatusWaiting, waiting: &scenario.WaitingForInfo{Kind: "signal", Call: p.Signal}}
	}
}

func (r *simRun) signalResume(s *sandbox.Suspension, value json.RawMessage) *agentloop.Resume {
	return &agentloop.Resume{Call: s.Call, Kind: agentloop.ResumeDelivered, Value: r.redactDelivered(value)}
}

// signalEntries is the report's account of the scenario's signals.
func (r *simRun) signalEntries() []scenario.SignalEntry {
	if r == nil || len(r.sigs) == 0 {
		return nil
	}
	out := make([]scenario.SignalEntry, len(r.sigs))
	for i, g := range r.sigs {
		e := scenario.SignalEntry{Name: g.name, AtMs: g.at.Milliseconds(), Consumed: g.consumed}
		if g.consumed {
			ms, seq, idx := g.consumedAt.Milliseconds(), g.seq, g.index
			e.ConsumedAtMs, e.Seq, e.Index = &ms, &seq, &idx
		}
		out[i] = e
	}
	return out
}
