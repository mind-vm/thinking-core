package workflow

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// replayRun is what makes a simulation a replay of an ended instance: its
// record, and the clock and seed it ran under. Unexported like shadowRun, so
// no file can say "answer from this record"; only the engine's replay path
// reads one from the database.
type replayRun struct {
	// Calls are all rows of the program script, forgotten ones included.
	Calls map[int]sandbox.CallRecord
	// Old is what the instance's call events say each call ended as, which
	// names the refusals that left no row.
	Old map[int]oldCall
	// Seed is never zero: readReplayRecord has already replaced a zero with the
	// production fallback, which depends on the real instance id.
	Seed  uint64
	Clock time.Time
	// Instance and Seq name the run the record is of. A child's id is derived
	// from its parent's session id, which in a simulation is a constant, so a
	// wf.wait that lists the children lists other ids than production's;
	// answers translates them. Empty for a record built by a test.
	Instance string
	Seq      int64
}

// answers is CallRecord.Answers with the one difference between a real run and
// its simulation taken out: the ids of the children the call lists. A child's
// id is a function of (session, seq, index) of the call that started it, so the
// production id of the child that call #i started is knowable here, and what a
// wait lists is compared as production wrote it.
func (r *replayRun) answers(rec sandbox.CallRecord, c sandbox.Call) bool {
	if r.Instance == "" || c.Name != "wf.wait" {
		return rec.Answers(c)
	}
	raw, err := json.Marshal(c.Args)
	if err != nil {
		return rec.Answers(c)
	}
	s := string(raw)
	for i := 0; i < c.Index; i++ {
		s = strings.ReplaceAll(s, childID(c.Session.ID, c.Session.Seq, i), childID(r.Instance, r.Seq, i))
	}
	var args []any
	if json.Unmarshal([]byte(s), &args) != nil {
		return rec.Answers(c)
	}
	c.Args = args
	return rec.Answers(c)
}

// replayEntropy hands the recorded seed to the program step, which draws the
// first eight bytes, and the scenario's seeded stream to anything after it.
func replayEntropy(seed uint64, rest io.Reader) io.Reader {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], seed)
	return io.MultiReader(bytes.NewReader(b[:]), rest)
}

// engineOwned says the engine, not the record, answers a call: wf.* drive
// stages, children, waits and signals through their own Simulate, and sleep
// and ask are waits. Answering one from a row would skip the state the
// replay's own run has to build. They are still judged by identity.
func engineOwned(name string) bool {
	return strings.HasPrefix(name, "wf.") || name == "sleep" || name == "ask"
}

// replayAnswerer is the record as a sandbox.Simulator. A recorded call answers
// a replayed one only at the same index and when CallRecord.Answers says it is
// the same call: the identity check is the guard, not the position, so after a
// divergence a later call whose identity still holds is still answered and one
// that does not falls to the scenario, the pack, or a gap.
type replayAnswerer struct {
	inner *scenario.Answerer
	run   *replayRun
	judge *replayJudge
	// onAnswered tells the recorder to report the call as recorded.
	onAnswered func(sandbox.Call)
}

func (a *replayAnswerer) Answer(ctx context.Context, c sandbox.Call, st *sandbox.SimState) (any, bool, error) {
	// A child's calls are answered by its scenario stub, never by this
	// instance's record: the indices of two scripts mean different calls.
	if c.Session.ID != simSession || engineOwned(c.Name) {
		return a.inner.Answer(ctx, c, st)
	}
	rec, ok := a.run.Calls[c.Index]
	if !ok || !a.run.answers(rec, c) {
		return a.inner.Answer(ctx, c, st)
	}
	a.judge.answered(c.Index)
	a.onAnswered(c)
	if rec.Err != "" {
		return nil, false, errors.New(rec.Err)
	}
	var v any
	if len(rec.Result) > 0 {
		if err := json.Unmarshal(rec.Result, &v); err != nil {
			return nil, false, fmt.Errorf("the recorded result of call #%d is not JSON: %w", c.Index, err)
		}
	}
	return v, true, nil
}

// replayJudge watches a replay from the two places that see what the record
// alone cannot: the policy (which sees a call before anything answers it, so
// it sees the calls a tightened policy now refuses) and the call events (what
// the script was finally given).
type replayJudge struct {
	run *replayRun

	mu   sync.Mutex
	seen map[int]dryCall
	evs  map[int]dryEvent
	done map[int]bool
}

func newReplayJudge(run *replayRun) *replayJudge {
	return &replayJudge{run: run, seen: map[int]dryCall{}, evs: map[int]dryEvent{}, done: map[int]bool{}}
}

func (j *replayJudge) answered(i int) {
	j.mu.Lock()
	j.done[i] = true
	j.mu.Unlock()
}

func (j *replayJudge) wrapPolicy(inner sandbox.Policy) sandbox.Policy {
	return sandbox.PolicyFunc(func(ctx context.Context, c sandbox.Call) sandbox.Decision {
		if c.Session.ID == simSession {
			rec, found := j.run.Calls[c.Index]
			j.mu.Lock()
			j.seen[c.Index] = dryCall{
				name: c.Name, answers: found && j.run.answers(rec, c), sensitive: c.Sensitive,
				marked: c.Sensitive && (c.Class == sandbox.Write || c.Class == sandbox.Irreversible),
			}
			j.mu.Unlock()
		}
		return inner.Decide(ctx, c)
	})
}

func (j *replayJudge) onEvent(ev agentloop.RunEvent) {
	if ev.Type != "sandbox_event" || ev.Args["kind"] != string(sandbox.EventCall) {
		return
	}
	p, _ := ev.Args["payload"].(map[string]any)
	if p == nil {
		return
	}
	i := int(asInt64(p["index"]))
	c := dryEvent{
		name: asString(p["name"]), verdict: asString(p["verdict"]), err: asString(p["error"]),
		line: int(asInt64(p["line"])), col: int(asInt64(p["col"])), sites: asSites(p["sites"]),
	}
	c.cached, _ = p["cached"].(bool)
	j.mu.Lock()
	defer j.mu.Unlock()
	// A recorded answer arrives from the simulator, not the cache, but it is
	// what migration's cache hit is: the record delivered to the script.
	c.cached = c.cached || j.done[i]
	// An engine-owned call is never answered from the record, but the script
	// was given what the engine's own simulation produced, which is not a
	// refusal; only a refusal or a wait is a difference here.
	if engineOwned(c.name) && !isRefusal(c.verdict) && c.verdict != "suspended" {
		c.cached = true
	}
	// As the recorder does: a script re-run after a wait meets its earlier
	// calls from the cache, and the first account of a call stands.
	if prev, ok := j.evs[i]; ok && c.cached && prev.verdict != "suspended" {
		return
	}
	j.evs[i] = c
}

// verdict walks the indices of the record and of the replay and names the
// first difference. The record is the account of production, so a call the new
// code makes that it never recorded, and a recorded call the new code never
// makes, are both differences.
func (j *replayJudge) verdict(code string, status string) *scenario.ReplayInfo {
	j.mu.Lock()
	defer j.mu.Unlock()
	info := &scenario.ReplayInfo{Recorded: len(j.run.Calls), Answered: len(j.done)}
	max := -1
	for _, m := range []func(func(int)){
		func(f func(int)) {
			for i := range j.run.Calls {
				f(i)
			}
		},
		func(f func(int)) {
			for i := range j.evs {
				f(i)
			}
		},
		func(f func(int)) {
			for i := range j.run.Old {
				f(i)
			}
		},
	} {
		m(func(i int) {
			if i > max {
				max = i
			}
		})
	}
	pos := func(ev dryEvent) (int, int) {
		if ev.line == 0 {
			return 0, 0
		}
		if sites := AuthorSites(code, [][2]int{{ev.line, ev.col}}); len(sites) > 0 {
			return sites[0][0], sites[0][1]
		}
		return 0, 0
	}
	var unrecorded []string
	limited := false
	for i := 0; i <= max; i++ {
		ev, ok := j.evs[i]
		if !ok {
			was, has := "", false
			if rec, found := j.run.Calls[i]; found {
				was, has = rec.Name, true
			} else if old, found := j.run.Old[i]; found {
				was, has = fmt.Sprintf("%s (%s)", old.name, old.verdict), true
			}
			if has && info.Divergence == nil {
				info.Divergence = &scenario.Divergence{Index: i, Was: was, Now: "(the end of the script)"}
				info.Reason = fmt.Sprintf("the record has call #%d (%s) and the new code never makes it; the run ended %s", i, was, status)
			}
			continue
		}
		if old, has := j.run.Old[i]; has && i == max && old.verdict == "suspended" && ev.verdict == "suspended" && old.name == ev.name {
			// An instance killed while it waited has a wait as its last call
			// and no row for it; a replay that waits in the same call is the
			// same account, not a call the record lacks.
			continue
		}
		div, reason, note := judgeCall(i, j.seen[i], ev, j.run.Calls, j.run.Old, false)
		switch note {
		case noteLimited:
			limited = true
		case noteUnrecorded:
			if !slices.Contains(unrecorded, ev.name) {
				unrecorded = append(unrecorded, ev.name)
			}
		}
		if div != nil && info.Divergence == nil {
			div.Line, div.Col = pos(ev)
			info.Divergence, info.Reason = div, reason
		}
	}
	sort.Strings(unrecorded)
	info.Unrecorded = unrecorded
	if limited {
		info.Limited = append(info.Limited, "sensitive_args_unchecked")
	}
	return info
}
