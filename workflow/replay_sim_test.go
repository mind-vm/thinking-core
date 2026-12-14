package workflow

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// None of these tests has a database: a replay is the in-memory half. The
// record they replay is taken from a real v1 run of the same engine, through
// the call cache the loop writes it into, which is how production's rows come
// to exist.

// keepCache is a call cache that remembers what it was given even after the
// loop forgets an ended script's rows, which is what the database does too.
type keepCache struct {
	sandbox.CallCache
	mu   sync.Mutex
	rows map[sandbox.CallKey]sandbox.CallRecord
}

func newKeepCache() *keepCache {
	return &keepCache{CallCache: sandbox.NewMemoryCallCache(), rows: map[sandbox.CallKey]sandbox.CallRecord{}}
}

func (k *keepCache) Put(ctx context.Context, key sandbox.CallKey, r sandbox.CallRecord) error {
	k.mu.Lock()
	k.rows[key] = r
	k.mu.Unlock()
	return k.CallCache.Put(ctx, key, r)
}

const replayWF = `
name: %s
definition:
  id: order
  kind: workflow
  packs: [crm.lookup, mailEffect, readInbox, vault.read, vault.peek, vault.write]
  allow_irreversible: [%s]
  code: |
%s
input: { order: "4711" }
%s
`

func replayYAML(name, allow, code, extra string) string {
	var b strings.Builder
	for _, l := range strings.Split(strings.TrimSpace(code), "\n") {
		b.WriteString("    " + l + "\n")
	}
	return fmt.Sprintf(replayWF, name, allow, strings.TrimRight(b.String(), "\n"), extra)
}

const v1Code = `
const k = crm.lookup(input.order);
let bad = "none";
try { crm.lookup("bad") } catch (e) { bad = e.message }
const mail = mailEffect(k.email);
const p = signal("go");
sleep(1000);
return { k: k.id, bad, mail, n: p.n, now: Date.now(), rnd: Math.random() };`

const v1Extra = `
functions:
  crm.lookup:
    sequence:
      - { returns: { id: "K-7", email: "a@x.example" } }
      - { error: "no such customer" }
signals:
  - { name: go, payload: { n: 2 }, at: 1h }
start: 2026-03-02T09:30:00Z
seed: 7
`

// The replay's own scenario carries no function answers at all: whatever
// production's calls returned must come from the record. Its start and seed
// differ from v1's, so only the record can make Date.now and Math.random agree.
const replayExtra = `
signals:
  - { name: go, payload: { n: 2 }, at: 1h }
start: 2031-01-01T00:00:00Z
seed: 99
`

type v1Capture struct {
	run *replayRun
	res scenario.Result
}

func capture(t *testing.T, r *simRig, sc *scenario.Scenario, def Definition) v1Capture {
	t.Helper()
	kc := newKeepCache()
	res := simulateRunWith(context.Background(), withSimDefaults(r.opts),
		SimulationInput{Scenario: sc, Definition: def}, 1, simHooks{calls: kc})
	if res.Status != scenario.StatusCompleted {
		t.Fatalf("v1 run: status %s (%s)", res.Status, res.Failure)
	}
	run := &replayRun{Calls: map[int]sandbox.CallRecord{}, Old: map[int]oldCall{}}
	for k, v := range kc.rows {
		if k.Session == simSession {
			run.Calls[k.Index] = v
		}
	}
	for _, c := range res.Calls {
		run.Old[c.Index] = oldCall{name: c.Name, verdict: c.Verdict}
	}
	var b [8]byte
	if _, err := seededEntropy(sc.SeedValue()).Read(b[:]); err != nil {
		t.Fatal(err)
	}
	run.Seed = binary.LittleEndian.Uint64(b[:])
	run.Clock = sc.StartTime()
	return v1Capture{run: run, res: res}
}

func replayRig(t *testing.T) *simRig {
	r := newSimRig(t)
	r.caps.add("vault.read", sandbox.FuncSpec{Name: "vault.read", Class: sandbox.Read, Sensitive: true, NoSimulation: "the vault is the world's"})
	r.caps.add("vault.peek", sandbox.FuncSpec{Name: "vault.peek", Class: sandbox.Read, Sensitive: true, NoSimulation: "the vault is the world's"})
	r.caps.add("vault.write", sandbox.FuncSpec{Name: "vault.write", Class: sandbox.Write, Sensitive: true,
		Simulate: func(sandbox.Call, *sandbox.SimState) (any, error) { return "stored", nil }})
	return r
}

func (r *simRig) replay(t *testing.T, run *replayRun, y, policy string) scenario.Result {
	t.Helper()
	sc := shadowScenario(t, y)
	sc.Replay = &scenario.Replay{}
	return simulateRunWith(context.Background(), withSimDefaults(r.opts),
		SimulationInput{Scenario: sc, Definition: draftOf(t, sc), Policy: json.RawMessage(policy), replayRun: run}, 1, simHooks{})
}

func v1(t *testing.T, r *simRig) v1Capture {
	t.Helper()
	sc := shadowScenario(t, replayYAML("v1", "mailEffect", v1Code, v1Extra))
	return capture(t, r, sc, draftOf(t, sc))
}

func engineOwnedRows(run *replayRun) int {
	n := 0
	for _, c := range run.Calls {
		if engineOwned(c.Name) {
			n++
		}
	}
	return n
}

// (a) The same code follows its record to the end: nothing diverges, every
// recorded call that is not the engine's answers a call, nothing is a gap, and
// the model is never asked. Date.now and Math.random equal the first run's
// although the replay's scenario starts elsewhere and seeds differently, which
// is (h).
func TestReplay_IdenticalCodeFollowsTheRecord(t *testing.T) {
	r := replayRig(t)
	cap := v1(t, r)
	if engineOwnedRows(cap.run) < 2 {
		t.Fatalf("v1 recorded no engine-owned calls: %+v", cap.run.Calls)
	}
	res := r.replay(t, cap.run, replayYAML("v1-again", "mailEffect", v1Code, replayExtra), "")
	if res.Status != scenario.StatusCompleted {
		t.Fatalf("status %s (%s)", res.Status, res.Failure)
	}
	rp := res.Replay
	if rp == nil || rp.Divergence != nil {
		t.Fatalf("replay = %+v", rp)
	}
	if want := len(cap.run.Calls) - engineOwnedRows(cap.run); rp.Answered != want || rp.Recorded != len(cap.run.Calls) {
		t.Errorf("answered %d of %d, want %d", rp.Answered, rp.Recorded, want)
	}
	if len(res.Gaps) != 0 || res.Model.Calls != 0 {
		t.Errorf("gaps %+v, model calls %d", res.Gaps, res.Model.Calls)
	}
	if c := callNamed(res, "crm.lookup"); c == nil || c.Source != "recorded" {
		t.Errorf("crm.lookup = %+v, want source recorded", c)
	}
	if !sameValue(res.Output, cap.res.Output) {
		t.Errorf("output %s, first run %s", res.Output, cap.res.Output)
	}
}

// (b) A call production has no row for diverges as "(no call recorded)"; the
// one after it, whose identity still holds, is answered from the record.
func TestReplay_CallWithNoRecordDivergesLaterOneIsStillAnswered(t *testing.T) {
	r := replayRig(t)
	cap := v1(t, r)
	// Index 1 is the second lookup: production left no row there.
	delete(cap.run.Calls, 1)
	delete(cap.run.Old, 1)
	res := r.replay(t, cap.run, replayYAML("v1-again", "mailEffect", v1Code, replayExtra+"functions:\n  crm.lookup: { error: \"no such customer\" }\n"), "")
	d := res.Replay.Divergence
	if d == nil || d.Index != 1 || d.Was != "(no call recorded)" || !strings.HasPrefix(d.Now, "crm.lookup") {
		t.Fatalf("divergence = %+v (%s)", d, res.Replay.Reason)
	}
	if d.Line == 0 {
		t.Errorf("no position for the divergence: %+v", d)
	}
	if c := callNamed(res, "mailEffect"); c == nil || c.Source != "recorded" {
		t.Errorf("mailEffect after the divergence = %+v, want source recorded", c)
	}
}

// (c) The same function with other arguments is named as such.
func TestReplay_SameNameOtherArguments(t *testing.T) {
	r := replayRig(t)
	cap := v1(t, r)
	code := strings.Replace(v1Code, "mailEffect(k.email)", `mailEffect("other@x.example")`, 1)
	res := r.replay(t, cap.run, replayYAML("v2", "mailEffect", code, replayExtra), "")
	d := res.Replay.Divergence
	if d == nil || d.Index != 2 || d.Was != "mailEffect with other arguments" || d.Now != "mailEffect" {
		t.Fatalf("divergence = %+v", d)
	}
	// The record's answer belongs to the call it was the account of; the
	// other call is answered by the effect's own simulation, not by it.
	if c := callNamed(res, "mailEffect"); c == nil || c.Source == "recorded" {
		t.Errorf("mailEffect = %+v, want an answer that is not the record's", c)
	}
}

// (d) A recorded error comes back as the error the script catches.
func TestReplay_RecordedErrorIsDelivered(t *testing.T) {
	r := replayRig(t)
	cap := v1(t, r)
	res := r.replay(t, cap.run, replayYAML("v1-again", "mailEffect", v1Code, replayExtra), "")
	var out struct{ Bad string }
	if err := json.Unmarshal(res.Output, &out); err != nil || !strings.Contains(out.Bad, "no such customer") {
		t.Fatalf("output %s (%v)", res.Output, err)
	}
	if res.Replay.Divergence != nil {
		t.Errorf("divergence = %+v", res.Replay.Divergence)
	}
}

// (e) wf.signal and sleep are never answered from the record, so the replay's
// own simulation drives them, but they are judged: a signal the new code no
// longer waits for is a divergence.
func TestReplay_EngineOwnedCallsAreNeverAnsweredFromTheRecord(t *testing.T) {
	r := replayRig(t)
	cap := v1(t, r)
	res := r.replay(t, cap.run, replayYAML("v1-again", "mailEffect", v1Code, replayExtra), "")
	for _, name := range []string{"wf.signal", "sleep"} {
		if c := callNamed(res, name); c == nil || c.Source == "recorded" {
			t.Errorf("%s = %+v, want an answer that is not the record's", name, c)
		}
	}
	// The record is not what delivered the signal: a replay with no signal in
	// its scenario waits for it, though production's row holds the payload.
	res = r.replay(t, cap.run, replayYAML("no-signal", "mailEffect", v1Code, "start: 2031-01-01T00:00:00Z\n"), "")
	if res.Status != scenario.StatusWaiting && res.WaitingFor == nil {
		t.Errorf("status %s: the record delivered the signal", res.Status)
	}
	code := strings.Replace(v1Code, `const p = signal("go");`, `const p = { n: 2 };`, 1)
	res = r.replay(t, cap.run, replayYAML("no-wait", "mailEffect", code, replayExtra), "")
	d := res.Replay.Divergence
	if d == nil || d.Index != 3 || d.Was != "wf.signal" || d.Now != "sleep" {
		t.Fatalf("divergence = %+v", d)
	}
}

// (f) A policy that now stops a call production answered (here the definition
// no longer allows the effect unasked, so it waits for a person) is a
// divergence, and the verdict names it. It is the policy wrapper that sees the
// call's identity before the refusal, so the answer cannot hide it.
func TestReplay_RefusedNowButAnsweredThenDiverges(t *testing.T) {
	r := replayRig(t)
	cap := v1(t, r)
	code := strings.Replace(v1Code, "const mail = mailEffect(k.email);", "let mail; try { mail = mailEffect(k.email) } catch (e) { mail = 'refused' }", 1)
	res := r.replay(t, cap.run, replayYAML("v2", "", code, replayExtra), "")
	d := res.Replay.Divergence
	if d == nil || d.Index != 2 || d.Was != "mailEffect (answered)" || !strings.HasPrefix(d.Now, "mailEffect (suspended") {
		t.Fatalf("divergence = %+v (%s)", d, res.Replay.Reason)
	}
}

// (g) A Sensitive Read leaves no row: it is listed as unrecorded, answered by
// the scenario, and is not a divergence. A marked Sensitive Write matches by
// name and says what could not be checked.
func TestReplay_SensitiveCallsAreUnrecordedOrLimited(t *testing.T) {
	r := replayRig(t)
	code := `
const k = crm.lookup(input.order);
const secret = vault.read("key");
vault.write({ amount: 12 });
return { k: k.id, secret };`
	extra := "functions:\n  crm.lookup: { returns: { id: \"K-7\" } }\n  vault.read: { returns: \"s3\" }\n"
	sc := shadowScenario(t, replayYAML("v1", "vault.write", code, extra))
	cap := capture(t, r, sc, draftOf(t, sc))
	if _, ok := cap.run.Calls[1]; ok {
		t.Fatalf("a Sensitive read left a row: %+v", cap.run.Calls[1])
	}
	res := r.replay(t, cap.run, replayYAML("again", "vault.write", code, "functions:\n  vault.read: { returns: \"s3\" }\n"), "")
	rp := res.Replay
	if rp.Divergence != nil {
		t.Fatalf("divergence = %+v (%s)", rp.Divergence, rp.Reason)
	}
	if len(rp.Unrecorded) != 1 || rp.Unrecorded[0] != "vault.read" {
		t.Errorf("unrecorded = %v", rp.Unrecorded)
	}
	if len(rp.Limited) != 1 || rp.Limited[0] != "sensitive_args_unchecked" {
		t.Errorf("limited = %v", rp.Limited)
	}
	if c := callNamed(res, "vault.read"); c == nil || c.Source != "scenario" {
		t.Errorf("vault.read = %+v", c)
	}
}

// (h) is checked by (a); this one pins the clock and seed on their own.
func TestReplay_ClockAndSeedComeFromTheRecord(t *testing.T) {
	r := replayRig(t)
	code := `return { now: Date.now(), rnd: Math.random() };`
	sc := shadowScenario(t, replayYAML("v1", "", code, "start: 2026-03-02T09:30:00Z\nseed: 7\n"))
	cap := capture(t, r, sc, draftOf(t, sc))
	res := r.replay(t, cap.run, replayYAML("again", "", code, "start: 2031-01-01T00:00:00Z\nseed: 99\n"), "")
	if !sameValue(res.Output, cap.res.Output) {
		t.Fatalf("output %s, first run %s", res.Output, cap.res.Output)
	}
	var out struct{ Now int64 }
	_ = json.Unmarshal(res.Output, &out)
	if got := time.UnixMilli(out.Now).UTC().Year(); got != 2026 {
		t.Errorf("Date.now is in %d", got)
	}
}

// (i) A script that ends before the record does names the first recorded call
// it never made.
func TestReplay_ScriptEndsEarly(t *testing.T) {
	r := replayRig(t)
	cap := v1(t, r)
	code := `const k = crm.lookup(input.order); return { k: k.id };`
	res := r.replay(t, cap.run, replayYAML("short", "mailEffect", code, replayExtra), "")
	d := res.Replay.Divergence
	if d == nil || d.Index != 1 || d.Now != "(the end of the script)" || d.Was != "crm.lookup" {
		t.Fatalf("divergence = %+v (%s)", d, res.Replay.Reason)
	}
}

// (j) A call the record does not hold and nothing else answers is a gap, never
// a real call, and the model is not asked. (A workflow has no ai(); a Read that
// only the world can answer is the nearest thing it can make.)
func TestReplay_CallWithNoRecordAndNoAnswerIsAGap(t *testing.T) {
	r := replayRig(t)
	cap := v1(t, r)
	code := `const k = crm.lookup(input.order); let s; try { s = readInbox() } catch (e) { s = "unread" } return { s };`
	res := r.replay(t, cap.run, replayYAML("inbox", "mailEffect", code, replayExtra), "")
	if g := gapFor(res, "readInbox"); g == nil {
		t.Fatalf("gaps = %+v", res.Gaps)
	}
	if res.Model.Calls != 0 || r.caps.real["readInbox"].Load() != 0 {
		t.Errorf("model calls = %d, real readInbox calls = %d", res.Model.Calls, r.caps.real["readInbox"].Load())
	}
	if res.Replay.Divergence == nil || res.Replay.Divergence.Index != 1 {
		t.Errorf("divergence = %+v", res.Replay.Divergence)
	}
}

// A handler's error is stored raw; the script is given it with the function's
// name in front. That is the same failure, not a divergence.
func TestReplay_RawRecordedErrorIsNotADivergence(t *testing.T) {
	r := replayRig(t)
	cap := v1(t, r)
	rec := cap.run.Calls[1]
	rec.Err = "no such customer"
	cap.run.Calls[1] = rec
	res := r.replay(t, cap.run, replayYAML("v1-again", "mailEffect", v1Code, replayExtra), "")
	if res.Replay.Divergence != nil {
		t.Fatalf("divergence = %+v (%s)", res.Replay.Divergence, res.Replay.Reason)
	}
	var out struct{ Bad string }
	if err := json.Unmarshal(res.Output, &out); err != nil || !strings.Contains(out.Bad, "no such customer") {
		t.Fatalf("output %s (%v)", res.Output, err)
	}
}

// A missing row proves nothing only for the very Sensitive call the events say
// the instance made.
func TestReplay_UnrecordedSensitiveCallNeedsItsAccount(t *testing.T) {
	r := replayRig(t)
	code := `const k = crm.lookup(input.order); const s = vault.read("key"); return { k: k.id, s };`
	extra := "functions:\n  crm.lookup: { returns: { id: \"K-7\" } }\n  vault.read: { returns: \"s3\" }\n  vault.peek: { returns: \"p\" }\n"
	sc := shadowScenario(t, replayYAML("v1", "mailEffect", code, extra))
	cap := capture(t, r, sc, draftOf(t, sc))
	again := func(code string) *scenario.ReplayInfo {
		return r.replay(t, cap.run, replayYAML("again", "mailEffect", code, extra), "").Replay
	}
	if rp := again(code); rp.Divergence != nil || len(rp.Unrecorded) != 1 {
		t.Fatalf("same code: %+v", rp)
	}
	if rp := again(strings.Replace(code, "vault.read", "vault.peek", 1)); rp.Divergence == nil || rp.Divergence.Index != 1 {
		t.Errorf("other sensitive name: %+v", rp)
	}
	if rp := again(strings.Replace(code, "return", `vault.read("again"); return`, 1)); rp.Divergence == nil || rp.Divergence.Index != 2 {
		t.Errorf("extra sensitive call: %+v", rp)
	}
	cap.run.Old[1] = oldCall{name: "vault.read", verdict: "deny"}
	if rp := again(code); rp.Divergence == nil || rp.Divergence.Index != 1 {
		t.Errorf("refused then: %+v", rp)
	}
}

// An instance killed while it waited: its last call is a wait with no row, and
// a replay of the same code that waits there matches.
func TestReplay_KilledWhileWaitingMatches(t *testing.T) {
	r := replayRig(t)
	cap := v1(t, r)
	for i := range cap.run.Calls {
		if i >= 3 {
			delete(cap.run.Calls, i)
		}
	}
	for i := range cap.run.Old {
		if i > 3 {
			delete(cap.run.Old, i)
		}
	}
	cap.run.Old[3] = oldCall{name: "wf.signal", verdict: "suspended"}
	res := r.replay(t, cap.run, replayYAML("again", "mailEffect", v1Code, "start: 2031-01-01T00:00:00Z\n"), "")
	if res.WaitingFor == nil {
		t.Fatalf("status %s: the replay did not wait", res.Status)
	}
	if rp := res.Replay; rp == nil || rp.Divergence != nil {
		t.Fatalf("replay = %+v", rp)
	}
}

// sameValue compares values, not bytes: an object a pack returned and the same
// object read back from the record list their keys in different orders.
func sameValue(a, b json.RawMessage) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}
