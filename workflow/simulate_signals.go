package workflow

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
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

	// no is its place in the scenario's list, for what is said about it, and
	// admitted says the engine's door has already counted it.
	no       int
	admitted bool
}

// newSimSignals reads the scenario's signals. The payload goes through what the
// engine's door does (normalised, redacted, held to the cap on what one call
// may return), so a simulated script sees the bytes a real one would and a
// payload the engine would refuse is refused here.
func newSimSignals(o *Options, sc *scenario.Scenario, def Definition) ([]*simSignal, error) {
	out := make([]*simSignal, 0, len(sc.Signals))
	for i, g := range sc.Signals {
		at, err := g.Arrival()
		if err != nil {
			return nil, fmt.Errorf("signals[%d].at: %w", i, err)
		}
		// The file's own form (Parse writes < and > as six bytes each) is not
		// what a sender posts: size and hash are of the unescaped text.
		raw, err := unescapedJSON(g.Payload)
		if err != nil {
			return nil, fmt.Errorf("signals[%d].payload: %w", i, err)
		}
		payload, err := normalizeSignalPayload(raw)
		if err != nil {
			return nil, fmt.Errorf("signals[%d].payload: %w", i, err)
		}
		payload = redactJSONWith(o.Redactor, payload)
		if err := checkDeliveredSize(def, payload); err != nil {
			return nil, fmt.Errorf("signals[%d].payload: %w", i, err)
		}
		out = append(out, &simSignal{name: g.Name, payload: payload, at: at, no: i})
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
	// How far the engine's door sees signals arrive before this wait is over,
	// and which one it takes straight off the door (see admit).
	horizon, direct := now, (*simSignal)(nil)
	switch {
	case pick != nil && (timeout == 0 || pick.at <= now+timeout):
		horizon = max(now, pick.at)
		if pick.at > now {
			direct = pick
		}
	case timeout > 0:
		horizon = now + timeout
	}
	if err := r.admit(horizon, direct); err != nil {
		return nil, &driveOut{status: scenario.StatusError, failure: err.Error()}
	}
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

// admit counts the signals that have arrived by horizon the way the engine's
// door does: one that finds maxBufferedSignals others already held, none taken
// by then, is refused, so the scenario is wrong and the run says so. The one a
// waiting instance takes straight off the door (direct) is exempt, as it is
// there: refusing it would strand the instance behind signals it does not
// wait for.
func (r *simRun) admit(horizon time.Duration, direct *simSignal) error {
	for _, g := range r.arrivals() {
		if g.admitted || g.at > horizon {
			continue
		}
		g.admitted = true
		held := 0
		for _, h := range r.sigs {
			if h != g && h.admitted && (!h.consumed || h.consumedAt > g.at) {
				held++
			}
		}
		if held >= maxBufferedSignals && g != direct {
			return fmt.Errorf("signals[%d]: the engine would refuse this signal: %w", g.no, ErrSignalBufferFull)
		}
	}
	return nil
}

// arrivals is the signals in the order the engine would see them sent.
func (r *simRun) arrivals() []*simSignal {
	out := slices.Clone(r.sigs)
	slices.SortStableFunc(out, func(a, b *simSignal) int { return cmp.Compare(a.at, b.at) })
	return out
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

func unescapedJSON(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return raw, nil
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}
