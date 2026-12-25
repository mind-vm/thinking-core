package flowstate

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/mind-vm/thinking-core/workflow/diagram"
)

// Event is one entry of an instance's feed, reduced to what the fold reads.
// It is not the store's type: the fold must run over events from a database,
// a test or a replayed log alike, and a field the store renames must not move
// the picture.
type Event struct {
	Type string
	// Time is carried for consumers that order or display events; the fold
	// itself orders by position in the slice and by the call's (Seq, Index),
	// never by the clock, so a skewed clock cannot reorder a run.
	Time  time.Time
	RunID string

	// Seq and Index name a gated call; Keyed is false for an event that does
	// not say which (approval events of an older version of the feed).
	Seq   int64
	Index int
	Keyed bool

	Name    string // call, agent or effect name
	Verdict string
	Error   string
	// Sites are the call's positions in the author's code, innermost first.
	Sites [][2]int

	Role       string
	ApprovalID string
	Status     string // approval_decided, agent_finished
	Stage      string // wait_timeout
	// Mode and Signal are a wait_timeout's: Mode "signal" is a signal() whose
	// deadline passed, and Signal names it. It has no stage, so it must never be
	// matched to a join by the stage alone.
	Mode   string
	Signal string
	// Label and Value are a branch event's: which way the when() at Sites[0]
	// went. The fold reads them as proof of the way taken, where an instance
	// whose feed has none (written before the event existed) is read by
	// guessing the route between its calls.
	Label string
	Value bool
	// Cause is "cancelled" on an agent_finished when the engine ended the
	// child itself (a race lost, a timeout) and not a person or a failure.
	Cause string
}

// AgentView is the instance as the fold needs to see it: what it is doing
// now, which the events alone cannot say (a sleep has no event of its own).
type AgentView struct {
	CodeHash string
	Status   string // created, running, waiting, sleeping, paused, completed, failed, killed
	WakeAt   *time.Time
	Failure  string
}

// The verdicts of a call account, as the gate reports them.
const (
	verdictSuspended = "suspended"
)

// failedVerdict reports whether a call that was decided was refused: the
// policy denied it, its arguments were invalid, a person declined or the
// approval ran out, or the function was not allowed to run.
func failedVerdict(v string) bool {
	switch v {
	case "deny", "invalid", "declined", "refused":
		return true
	}
	return false
}

type key struct {
	seq   int64
	index int
}

type call struct {
	key     key
	node    string
	name    string
	sites   string // where in the code, to tell a repeat of the call from the next pass
	status  string
	message string
}

// Fold is the state of an instance over its diagram: events are the instance's
// feed, oldest first, cur what it is doing now.
//
// Only the current run counts. continueAsNew starts a new run of the same
// instance, and the diagram is the picture of one run, so what an earlier run
// did is not shown (the run is the one that began with the latest run_id).
func Fold(g *diagram.Graph, cur AgentView, events []Event) State {
	events = currentRun(events)
	events = sinceMigration(events)

	calls := map[key]*Event{}
	approvals := map[key]Event{} // pending or decided, by call
	decided := map[string]Event{}
	effects := map[key]Event{}
	started := map[key]Event{}
	finished := map[key]Event{}
	var timeouts []Event
	for _, ev := range events {
		k := key{ev.Seq, ev.Index}
		switch ev.Type {
		case "call":
			if old, ok := calls[k]; ok && old.Verdict != verdictSuspended && ev.Verdict == verdictSuspended {
				// A suspended account is only ever replaced by the call's
				// later account; the reverse would show a finished call as
				// waiting again.
				continue
			}
			e := ev
			calls[k] = &e
		case "approval", "approval_handed_over":
			// Handed over it is the same question to somebody else.
			if ev.Keyed {
				approvals[k] = ev
			}
		case "approval_decided":
			decided[ev.ApprovalID] = ev
		case "effect_queued", "effect_delivered", "effect_failed", "effect_unclear", "effect_resolved", "effect_blocked":
			if ev.Keyed {
				effects[k] = ev
			}
		case "agent_started":
			if ev.Keyed {
				started[k] = ev
			}
		case "agent_finished":
			if ev.Keyed {
				finished[k] = ev
			}
		case "wait_timeout":
			timeouts = append(timeouts, ev)
		}
	}

	ix := newIndex(g)
	arms := observedArms(g, events)
	ix.arms = arms
	keys := make([]key, 0, len(calls))
	for k := range calls {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].seq != keys[j].seq {
			return keys[i].seq < keys[j].seq
		}
		return keys[i].index < keys[j].index
	})

	var seq []call
	for _, k := range keys {
		ev := calls[k]
		sites := make([]diagram.Pos, 0, len(ev.Sites))
		for _, s := range ev.Sites {
			sites = append(sites, diagram.Pos{Line: s[0], Col: s[1]})
		}
		id, ok := g.Locate(sites)
		if !ok {
			continue
		}
		if n := ix.node[id]; n.Type == diagram.KindFork {
			// The wait at a fork is the join waiting: the fork itself makes
			// no call of its own.
			if j, ok := g.JoinOf(id); ok {
				id = j
			}
		}
		c := call{key: k, node: id, name: ev.Name, sites: fmt.Sprint(ev.Sites)}
		c.status, c.message = callStatus(ix, id, *ev, cur, started, finished)
		// A call that failed stays failed whatever else the feed says about
		// it: an approval granted and then a handler that threw is an error.
		failed := c.status == StatusError
		if ap, ok := approvals[k]; ok {
			if d, done := decided[ap.ApprovalID]; done {
				ds, dm := decision(d)
				if !failed || ev.Error == "" && ds == StatusError {
					// A refusal's own words are better than the verdict's;
					// a grant never turns a failed call into a done one.
					c.status, c.message = ds, dm
				}
			} else if ev.Verdict == verdictSuspended {
				// A call account that already says granted or declined
				// outranks an approval event with no decision after it:
				// the decision's event may simply not have been read yet.
				c.status, c.message = StatusRunning, waitsForApproval(ix, id, ap)
			}
		}
		if ef, ok := effects[k]; ok && !failed {
			switch ef.Type {
			case "effect_queued":
				c.status, c.message = StatusQueued, ""
			case "effect_delivered":
				c.status, c.message = StatusDone, ""
			case "effect_failed":
				c.status, c.message = StatusError, clip(ef.Error)
			case "effect_unclear":
				c.status, c.message = StatusError, clip("may or may not have happened, a person has to say: "+ef.Error)
			case "effect_blocked":
				c.status, c.message = StatusRunning, clip("wartet auf neue Anmeldung: "+ef.Error)
			case "effect_resolved":
				switch ef.Status {
				case "performed":
					c.status, c.message = StatusDone, ""
				case "retry":
					c.status, c.message = StatusQueued, ""
				case "abandon":
					c.status, c.message = StatusError, "given up by a person"
				case "cancel":
					c.status, c.message = StatusSkipped, "zurückgenommen"
				}
			}
		}
		// The end of a child is on the feed whether or not its start was read
		// (the first phase writes the start before the run's steps).
		if fin, done := finished[k]; done && !failed {
			switch {
			case fin.Status == "completed":
			case fin.Cause == "cancelled":
				// The engine stopped it because the wait no longer needed it:
				// not a failure of the arm.
				c.status, c.message = StatusSkipped, "abgebrochen"
			default:
				c.status, c.message = StatusError, childEnd(fin.Status)
			}
		} else if st, ok := started[k]; ok && !done && !failed {
			c.status, c.message = StatusRunning, "läuft: "+st.Name
		}
		seq = append(seq, c)
	}

	visits := entries(seq)
	timedOut(ix, visits, timeouts)

	ended := false
	switch cur.Status {
	case "completed":
		ended = true
	case "failed", "killed":
		running := false
		for i := range visits {
			if visits[i].Status == StatusRunning {
				running = true
				visits[i].Status = StatusError
				visits[i].Message = "gestoppt"
				if cur.Status == "failed" && cur.Failure != "" {
					visits[i].Message = clip(cur.Failure)
				}
			}
		}
		// A run can fail after its last call went well (the script threw on
		// the result). The fold cannot tell which node the throw belongs to,
		// so the failure is shown on the last node the run reached: it is
		// where the run stopped, which is the part the reader needs.
		if cur.Status == "failed" && !running && len(visits) > 0 && visits[len(visits)-1].Status != StatusError {
			last := &visits[len(visits)-1]
			last.Status = StatusError
			last.Message = "gestoppt"
			if cur.Failure != "" {
				last.Message = clip(cur.Failure)
			}
		}
	case "paused":
		// The instance is not going on until someone resumes it; what looked
		// like waiting or running is neither.
		for i := range visits {
			if visits[i].Status == StatusRunning {
				visits[i].Status = StatusWarning
				visits[i].Message = "pausiert"
			}
		}
	}
	st := replay(g, visits, ended, arms)
	st.CodeHash = cur.CodeHash
	return st
}

// observedArms reads the branch events as the ways out of each branch node the
// run was seen to take. A node appears only with at least one known arm: a
// when() the diagram does not draw, or a switch's (no verdict), says nothing
// about the way and leaves routing to guess as before. Both values seen means
// both arms are open, which is the same as nothing known, and costs nothing.
func observedArms(g *diagram.Graph, events []Event) map[string]map[string]bool {
	var out map[string]map[string]bool
	for _, ev := range events {
		if ev.Type != "branch" || len(ev.Sites) == 0 {
			continue
		}
		w, ok := g.WhenAt(diagram.Pos{Line: ev.Sites[0][0], Col: ev.Sites[0][1]})
		if !ok {
			continue
		}
		handle := w.False
		if ev.Value {
			handle = w.True
		}
		if handle == "" {
			continue
		}
		if out == nil {
			out = map[string]map[string]bool{}
		}
		if out[w.Node] == nil {
			out[w.Node] = map[string]bool{}
		}
		out[w.Node][handle] = true
	}
	return out
}

// currentRun keeps the events from the first one of the latest run on. Events
// that carry no run (an approval, an effect) are placed by where they sit in
// the feed: after the first event of the run they belong to.
func currentRun(events []Event) []Event {
	latest, start := "", 0
	for i, ev := range events {
		if ev.RunID != "" && ev.RunID != latest {
			latest, start = ev.RunID, i
		}
	}
	return events[start:]
}

// sinceMigration drops the branch events written before the instance's latest
// migration. A branch event names a when() by its position in the code the
// instance ran then; after a migration the diagram is the new version's, and
// the old position can be a different when() there. The migration writes the
// outcomes again in the new code's positions, after its own event. Call events
// need no such cut: a call is keyed by (seq, index), which a migration does not
// move, and the later account of a call replaces the earlier, so the call
// events the migration wrote again are the ones that place it.
func sinceMigration(events []Event) []Event {
	last := -1
	for i, ev := range events {
		if ev.Type == "migrated" {
			last = i
		}
	}
	if last < 0 {
		return events
	}
	out := make([]Event, 0, len(events))
	for i, ev := range events {
		if ev.Type == "branch" && i < last {
			continue
		}
		out = append(out, ev)
	}
	return out
}

// callStatus is what a call's own account says about its node, before the
// events that say more (approval, effect, child) are laid over it.
func callStatus(ix *index, node string, ev Event, cur AgentView, started, finished map[key]Event) (string, string) {
	if failedVerdict(ev.Verdict) || ev.Error != "" {
		msg := ev.Error
		if msg == "" {
			msg = verdictText(ev.Verdict)
		}
		return StatusError, clip(msg)
	}
	if ev.Verdict != verdictSuspended {
		return StatusDone, ""
	}
	n := ix.node[node]
	switch n.Type {
	case diagram.KindWait:
		if sig, _ := n.Data["signal"].(string); sig != "" {
			return StatusRunning, "wartet auf Signal „" + sig + "“"
		}
		if cur.Status == "sleeping" && cur.WakeAt != nil {
			return StatusRunning, "wartet bis " + cur.WakeAt.UTC().Format(time.RFC3339)
		}
		return StatusRunning, "wartet"
	case diagram.KindAgent:
		name, _ := n.Data["agent"].(string)
		return StatusRunning, "wartet auf " + name
	case diagram.KindJoin:
		var names []string
		for k, st := range started {
			if _, done := finished[k]; !done {
				names = append(names, st.Name)
			}
		}
		sort.Strings(names)
		if len(names) == 0 {
			return StatusRunning, "wartet auf die Ergebnisse"
		}
		return StatusRunning, "wartet auf " + strings.Join(names, ", ")
	}
	return StatusRunning, "wartet"
}

// waitsForApproval names who is asked. A question the policy raised (a
// target a third party wrote, say) is addressed to no role, so the node says
// only that it waits for a person.
func waitsForApproval(ix *index, node string, ap Event) string {
	role := ap.Role
	if role == "" {
		role, _ = ix.node[node].Data["role"].(string)
	}
	if role == "" {
		return "wartet auf Freigabe"
	}
	return "wartet auf " + role
}

func decision(d Event) (string, string) {
	switch d.Status {
	case "approved", "granted":
		return StatusDone, ""
	case "expired":
		return StatusError, "Frist abgelaufen"
	case "withdrawn":
		return StatusError, "zurückgezogen"
	}
	return StatusError, "abgelehnt"
}

func childEnd(status string) string {
	if status == "killed" {
		return "abgebrochen"
	}
	return "fehlgeschlagen"
}

func verdictText(v string) string {
	switch v {
	case "deny":
		return "nicht erlaubt"
	case "invalid":
		return "ungültiger Aufruf"
	case "declined":
		return "nicht freigegeben"
	case "refused":
		return "verweigert"
	}
	return "fehlgeschlagen"
}

// clip keeps a message short enough for a tooltip.
func clip(s string) string {
	const max = 200
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

// entries folds the calls of a run into the visits of nodes. Consecutive calls
// at one node are one visit (an agent() is a spawn and a wait on one line). A
// new pass starts when the same call, by name and by where in the code it was
// made, comes again: that is the next turn of a loop. The same function called
// from two places in one box is still one visit.
func entries(calls []call) []Visit {
	var out []Visit
	var last string
	seen := map[string]bool{}
	for _, c := range calls {
		id := c.name + "@" + c.sites
		if len(out) > 0 && c.node == last && !seen[id] {
			v := &out[len(out)-1]
			*v = combine(*v, Visit{Node: c.node, Status: c.status, Message: c.message})
			seen[id] = true
			continue
		}
		out = append(out, Visit{Node: c.node, Status: c.status, Message: c.message})
		last = c.node
		seen = map[string]bool{id: true}
	}
	return out
}

// combine says what one visit that made several calls shows: a wait beats
// everything, because the node is not finished, then a failure, then a queued
// effect.
func combine(a, b Visit) Visit {
	rank := map[string]int{StatusRunning: 4, StatusError: 3, StatusQueued: 2, StatusDone: 1, StatusSkipped: 0}
	if rank[b.Status] > rank[a.Status] {
		return b
	}
	return a
}

// timedOut marks the waits whose deadline ran out. A join's wait_timeout names
// the stage but not the call, so the k-th timeout of a stage is the k-th join
// entered in it, which is where a run waits at most once per pass. A signal's
// names the signal instead and has no stage: it is read apart, first, because
// the stage test below lets an event with no stage match every join, and a
// timed-out signal() would turn a join of the same stage red.
func timedOut(ix *index, visits []Visit, timeouts []Event) {
	used := map[int]bool{}
	for _, t := range timeouts {
		if t.Mode == "signal" {
			for i, v := range visits {
				if used[i] || ix.node[v.Node].Type != diagram.KindWait {
					continue
				}
				if sig, _ := ix.node[v.Node].Data["signal"].(string); sig != t.Signal {
					continue
				}
				used[i] = true
				// Not an error: a signal that never came is one of the two
				// outcomes the script asked for with a timeout.
				visits[i].Status, visits[i].Message = StatusDone, "Frist abgelaufen, ohne Signal"
				break
			}
			continue
		}
		pick := -1
		for i, v := range visits {
			if used[i] || ix.node[v.Node].Type != diagram.KindJoin {
				continue
			}
			if s, _ := ix.node[v.Node].Data["stage"].(string); t.Stage != "" && s != t.Stage {
				continue
			}
			pick = i
			break
		}
		if pick < 0 {
			continue
		}
		used[pick] = true
		visits[pick].Status, visits[pick].Message = StatusError, "Frist abgelaufen"
	}
}
