package workflow

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/pgstore"
)

// signalApprovalFlow draws a random number first so the seed it ran under
// shows in its output, then waits for an approval and a signal: the two kinds
// of call whose answers a replay is most likely to get wrong.
const signalApprovalFlow = `
const r = Math.random();
const ok = approve("finance", { id: 1 });
const p = signal("go");
return { ok, n: p.n, r };`

// finishedInstance runs signalApprovalFlow through the engine to its end, so
// the record it leaves is the one production leaves (forgotten, all of it).
func finishedInstance(t *testing.T, r *rig) Agent {
	t.Helper()
	r.defineWorkflow("replayed", signalApprovalFlow)
	r.run()
	ag := r.startInstance("replayed", `null`)
	ap := r.waitApproval("pending")
	if err := r.decide(ap.ID, true, Actor{Name: "fiona", Roles: []string{"finance"}}); err != nil {
		t.Fatal(err)
	}
	r.mustSend(ag.ID, "go", `{"n":3}`)
	return r.waitStatus(ag.ID, StatusCompleted, wait)
}

func (r *rig) readRecord(id string) (replayRecord, string) {
	r.t.Helper()
	rec, why, err := readReplayRecord(context.Background(), r.pool, id)
	if err != nil {
		r.t.Fatal(err)
	}
	return rec, why
}

// The record of an instance that waited for an approval and a signal is every
// call that ran, in index order, though the engine forgot all of them when the
// script ended.
func TestReplayRecord_IsWhatRan(t *testing.T) {
	r := newRig(t, nil)
	ag := finishedInstance(t, r)
	ctx := context.Background()

	if live := r.count(`SELECT count(*) FROM pack_calls WHERE session_id = $1 AND forgotten_at IS NULL`, ag.ID); live != 0 {
		t.Fatalf("%d live rows after the end: the premise (an ended script is forgotten) is gone", live)
	}
	rows, err := r.pool.Query(ctx, `SELECT call_index, name FROM pack_calls WHERE session_id = $1 ORDER BY call_index`, ag.ID)
	if err != nil {
		t.Fatal(err)
	}
	ran := map[int]string{}
	for rows.Next() {
		var i int
		var n string
		if err := rows.Scan(&i, &n); err != nil {
			t.Fatal(err)
		}
		ran[i] = n
	}
	rows.Close()
	if len(ran) < 2 {
		t.Fatalf("the instance ran %v, want at least the approval and the signal", ran)
	}

	rec, why := r.readRecord(ag.ID)
	if why != "" {
		t.Fatalf("refused: %s", why)
	}
	if len(rec.Calls) != len(ran) {
		t.Fatalf("record has %d calls, %d ran", len(rec.Calls), len(ran))
	}
	for i, n := range ran {
		if rec.Calls[i].Name != n {
			t.Errorf("call %d = %q, ran %q", i, rec.Calls[i].Name, n)
		}
	}
	// The signal's record is the value it delivered.
	for i, c := range rec.Calls {
		if c.Name == "wf.signal" && string(c.Result) != `{"payload":{"n":3},"timedOut":false}` {
			t.Errorf("call %d (the signal) result = %s", i, c.Result)
		}
	}
	var seq int64
	if err := r.pool.QueryRow(ctx, `SELECT seq FROM steps WHERE session_id = $1 AND step_type = 'execute_js'`, ag.ID).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	if rec.Seq != seq {
		t.Errorf("seq = %d, want the program step %d", rec.Seq, seq)
	}
	if rec.Seed == 0 || rec.ClockMs == 0 {
		t.Errorf("seed %d clock %d: the step stores both", rec.Seed, rec.ClockMs)
	}
	if len(rec.Old) == 0 {
		t.Errorf("no old call accounts: the events of the calls were not read")
	}
}

// Forgotten is done, not replaced: ForScript sees nothing of an ended
// script, RecordOf sees all of it.
func TestReplayRecord_ForgottenRowsAreEvidence(t *testing.T) {
	r := newRig(t, nil)
	ag := finishedInstance(t, r)
	ctx := context.Background()
	var seq int64
	if err := r.pool.QueryRow(ctx, `SELECT seq FROM steps WHERE session_id = $1 AND step_type = 'execute_js'`, ag.ID).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	st := pgstore.New(r.pool)
	live, err := st.Calls().ForScript(ctx, ag.ID, seq)
	if err != nil {
		t.Fatal(err)
	}
	all, err := st.Calls().RecordOf(ctx, ag.ID, seq)
	if err != nil {
		t.Fatal(err)
	}
	if len(live) != 0 || len(all) < 2 {
		t.Fatalf("live %d, record %d: want none live and the whole script recorded", len(live), len(all))
	}
}

// The fingerprint is what a queued replay checks again at its run: stable
// while the record holds, different once a row changed.
func TestReplayRecord_FingerprintFollowsTheRecord(t *testing.T) {
	r := newRig(t, nil)
	ag := finishedInstance(t, r)
	a, _ := r.readRecord(ag.ID)
	b, _ := r.readRecord(ag.ID)
	if a.Fingerprint == "" || a.Fingerprint != b.Fingerprint {
		t.Fatalf("fingerprint %q then %q", a.Fingerprint, b.Fingerprint)
	}
	if _, err := r.pool.Exec(context.Background(), `UPDATE pack_calls SET err = 'boom' WHERE session_id = $1 AND call_index = 0`, ag.ID); err != nil {
		t.Fatal(err)
	}
	c, _ := r.readRecord(ag.ID)
	if c.Fingerprint == a.Fingerprint {
		t.Error("an altered row left the fingerprint as it was")
	}
}

// A step without a stored seed (written before they existed) ran with the
// fallback agentloop derives from the instance id; the record must carry that
// one, not 0 and not one the simulation's own session id would give. Seen by
// what the script drew: the random number it returned is the first of the
// sequence the record's seed gives.
func TestReplayRecord_SeedZeroTakesProductionsFallback(t *testing.T) {
	r := newRig(t, nil)
	r.defineWorkflow("replayed", signalApprovalFlow)
	r.run()
	ag := r.startInstance("replayed", `null`)
	ap := r.waitApproval("pending")
	ctx := context.Background()
	// The step as an old engine wrote it: no clock, no seed.
	if _, err := r.pool.Exec(ctx, `UPDATE steps SET tool_args = (tool_args::jsonb - 'seed' - 'clock_ms')::json WHERE session_id = $1 AND step_type = 'execute_js'`, ag.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.decide(ap.ID, true, Actor{Name: "fiona", Roles: []string{"finance"}}); err != nil {
		t.Fatal(err)
	}
	r.mustSend(ag.ID, "go", `{"n":3}`)
	got := r.waitStatus(ag.ID, StatusCompleted, wait)
	var out struct{ R float64 }
	if err := json.Unmarshal([]byte(*got.Output), &out); err != nil {
		t.Fatal(err)
	}

	rec, why := r.readRecord(ag.ID)
	if why != "" || rec.Seed == 0 || rec.ClockMs == 0 {
		t.Fatalf("why %q seed %d clock %d", why, rec.Seed, rec.ClockMs)
	}
	sb := sandbox.New()
	sb.SetDeterminism(&sandbox.Determinism{Start: sbTime(rec.ClockMs), Seed: rec.Seed})
	_, ret, err := sb.ExecuteTurn(`state.r = Math.random()`, nil)
	if err != nil {
		t.Fatal(err)
	}
	var want struct{ R float64 }
	if err := json.Unmarshal(ret, &want); err != nil || want.R == 0 {
		t.Fatalf("%s: %v", ret, err)
	}
	if out.R != want.R {
		t.Errorf("production drew %v, the record's seed draws %v", out.R, want.R)
	}
	// The uuid column finds an uppercase id too; the fallback must still be
	// what production hashed, its own lowercase id.
	upper, why := r.readRecord(strings.ToUpper(ag.ID))
	if why != "" || upper.Seed != rec.Seed {
		t.Errorf("uppercase id: why %q seed %d, want %d", why, upper.Seed, rec.Seed)
	}
}

// Replay is per run and per program: an agent has no program record, and an
// instance that continued as new has two.
func TestReplayRecord_Refusals(t *testing.T) {
	r := newRig(t, nil)
	ag := finishedInstance(t, r)
	ctx := context.Background()
	if _, why := r.readRecord("00000000-0000-4000-8000-000000000000"); why == "" {
		t.Error("an instance with no steps was not refused")
	}
	if _, err := r.pool.Exec(ctx,
		`INSERT INTO steps (session_id, run_id, step_type, content, tool_args, created_at)
		 SELECT session_id, run_id, step_type, content, tool_args, now() FROM steps WHERE session_id = $1 AND step_type = 'execute_js'`, ag.ID); err != nil {
		t.Fatal(err)
	}
	if _, why := r.readRecord(ag.ID); why == "" {
		t.Error("two program steps were not refused")
	}
}

func sbTime(ms int64) time.Time { return time.UnixMilli(ms) }
