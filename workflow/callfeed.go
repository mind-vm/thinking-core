package workflow

import (
	"sort"
	"sync"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
)

// callFeed collects what the gate said about each call during one phase, so
// the commit can put it on the instance's feed next to the steps. It is the
// engine-side twin of simRecorder's event handling and keeps its dedupe: the
// first account of a call stands, and only a "suspended" one is replaced by
// the later account of the same call.
//
// Cached accounts are not kept at all, unlike in a simulation. A simulation
// has one recorder for the whole run, so the first account is always in it; a
// phase has only its own, and a script that waited replays its earlier calls
// from the cache. Their real accounts were committed by the phase that ran
// them, and writing the replay again would put every call on the feed once per
// wait.
type callFeed struct {
	mu     sync.Mutex
	events map[callID]callEvent
	order  []callID
}

func newCallFeed() *callFeed { return &callFeed{events: map[callID]callEvent{}} }

// sink returns the StepRequest's OnEvent, passing every event on to next too
// (the tracing sink, nil without a tracer).
func (f *callFeed) sink(next func(agentloop.RunEvent)) func(agentloop.RunEvent) {
	return func(ev agentloop.RunEvent) {
		if next != nil {
			next(ev)
		}
		f.observe(ev)
	}
}

func (f *callFeed) observe(ev agentloop.RunEvent) {
	if ev.Type != "sandbox_event" || ev.Args["kind"] != string(sandbox.EventCall) {
		return
	}
	p, _ := ev.Args["payload"].(map[string]any)
	if p == nil {
		return
	}
	if cached, _ := p["cached"].(bool); cached {
		return
	}
	ce := callEvent{
		name:    asString(p["name"]),
		verdict: asString(p["verdict"]),
		sites:   asSites(p["sites"]),
	}
	if len(ce.sites) == 0 {
		// Nothing to place on a diagram: a call that did not come from a script.
		return
	}
	id := callID{seq: asInt64(p["seq"]), index: int(asInt64(p["index"]))}
	f.mu.Lock()
	defer f.mu.Unlock()
	if prev, exists := f.events[id]; exists && prev.verdict != "suspended" {
		return
	} else if !exists {
		f.order = append(f.order, id)
	}
	f.events[id] = ce
}

// feedCall is one "call" event, in the author's coordinates.
type feedCall struct {
	Seq     int64
	Index   int
	Name    string
	Verdict string
	Line    int
	Col     int
	Sites   [][2]int
}

// calls are the collected accounts in call order. code is the workflow's own
// code: the gate counted from the wrapped script, and a site that falls
// outside the author's code (the wrapper's own frame) leaves nothing to show.
func (f *callFeed) calls(code string) []feedCall {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := append([]callID(nil), f.order...)
	sort.Slice(ids, func(i, j int) bool {
		if ids[i].seq != ids[j].seq {
			return ids[i].seq < ids[j].seq
		}
		return ids[i].index < ids[j].index
	})
	var out []feedCall
	for _, id := range ids {
		ev := f.events[id]
		sites := AuthorSites(code, ev.sites)
		if len(sites) == 0 {
			continue
		}
		out = append(out, feedCall{
			Seq: id.seq, Index: id.index, Name: ev.name, Verdict: ev.verdict,
			Line: sites[0][0], Col: sites[0][1], Sites: sites,
		})
	}
	return out
}
