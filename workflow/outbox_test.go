package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

// recorder is the receiver of an Effect in a test: it keeps every Delivery it
// was handed and answers each attempt with fail(attempt).
type recorder struct {
	mu   sync.Mutex
	got  []Delivery
	fail func(attempt int) error
}

func (r *recorder) deliver(_ context.Context, d Delivery) error {
	r.mu.Lock()
	r.got = append(r.got, d)
	fail := r.fail
	r.mu.Unlock()
	if fail != nil {
		return fail(d.Attempt)
	}
	return nil
}

func (r *recorder) deliveries() []Delivery {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Delivery(nil), r.got...)
}

func (r *recorder) count() int { return len(r.deliveries()) }

// notifyEffect is the effect of every scenario here: an Irreversible mail the
// definition allowlists, so the gate lets it through and only the outbox is
// under test.
func notifyEffect(rec *recorder) Effect {
	return Effect{
		Class:   sandbox.Irreversible,
		Prompt:  "declare function notify(to: string): void;",
		Deliver: rec.deliver,
	}
}

// effectRig is a rig with countWrite and a notify effect. Backoff is a few
// milliseconds so a retry does not make a test wait for River's default.
func effectRig(t *testing.T, rec *recorder, mod func(*Options), replies ...string) (*rig, effects) {
	t.Helper()
	f := newEffects()
	r := newRig(t, func(o *Options) {
		f.with(o)
		o.Effects = map[string]Effect{"notify": notifyEffect(rec)}
		o.EffectBackoff = func(int) time.Duration { return 20 * time.Millisecond }
		if mod != nil {
			mod(o)
		}
	}, replies...)
	return r, f
}

func (r *rig) defineAllowing(id string, packs, allow []string) {
	r.t.Helper()
	if _, err := r.eng.PutDefinition(context.Background(), r.tenant.ID,
		Definition{ID: id, Model: "m", Packs: packs, AllowIrreversible: allow}); err != nil {
		r.t.Fatal(err)
	}
}

const writeThenNotify = `countWrite("a");
var r = notify("bob@x");
answer(r.status)`

type outboxRow struct {
	Status   string
	Attempts int
	Err      string
	Key      string
}

func (r *rig) outbox(agentID string) []outboxRow {
	r.t.Helper()
	rows, err := r.pool.Query(context.Background(),
		`SELECT status, attempts, coalesce(last_error, ''), idem_key FROM outbox WHERE agent_id = $1 ORDER BY created_at, id`, agentID)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var out []outboxRow
	for rows.Next() {
		var o outboxRow
		if err := rows.Scan(&o.Status, &o.Attempts, &o.Err, &o.Key); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, o)
	}
	return out
}

func (r *rig) waitOutbox(agentID, status string) outboxRow {
	r.t.Helper()
	var row outboxRow
	eventually(r.t, "the outbox row to be "+status, wait, func() bool {
		rows := r.outbox(agentID)
		if len(rows) != 1 {
			return false
		}
		row = rows[0]
		return row.Status == status
	})
	return row
}

func (r *rig) eventCount(agentID, typ string) int {
	return r.count(`SELECT count(*) FROM events WHERE agent_id = $1 AND type = $2`, agentID, typ)
}

func (r *rig) callRows(agentID, name string) int {
	return r.count(`SELECT count(*) FROM pack_calls WHERE session_id = $1 AND name = $2`, agentID, name)
}

// (a) The receipt is what the script sees; the effect happens after the
// phase committed, once, under the key the receiver can dedupe on.
func TestOutbox_DeliversOnceAfterTheCommit(t *testing.T) {
	rec := &recorder{}
	r, _ := effectRig(t, rec, nil, fakellm.Script(writeThenNotify))
	r.defineAllowing("a", []string{"countWrite", "notify"}, []string{"notify"})
	ag := r.start("a", "go")
	r.run()
	r.waitStatus(ag.ID, StatusCompleted, wait)

	row := r.waitOutbox(ag.ID, "delivered")
	got := rec.deliveries()
	if len(got) != 1 {
		t.Fatalf("deliveries = %d, want 1", len(got))
	}
	d := got[0]
	if d.Key != row.Key || !strings.HasPrefix(d.Key, ag.ID+":") || !strings.HasSuffix(d.Key, ":1") {
		t.Fatalf("key = %q, want <agent>:<seq>:1 (notify is the second gated call)", d.Key)
	}
	if d.AgentID != ag.ID || d.TenantID != r.tenant.ID || d.Name != "notify" || d.Attempt != 1 {
		t.Fatalf("delivery = %+v", d)
	}
	var args []any
	if err := json.Unmarshal(d.Args, &args); err != nil || len(args) != 1 || args[0] != "bob@x" {
		t.Fatalf("args = %s (%v), want [\"bob@x\"]", d.Args, err)
	}
	steps := r.steps(ag.ID)
	if last := steps[len(steps)-1]; last.StepType != "response" || last.Content != "queued" {
		t.Fatalf("last step = %s %q, want the answer \"queued\": the script sees a receipt, not the outcome", last.StepType, last.Content)
	}
	if r.eventCount(ag.ID, "effect_queued") != 1 || r.eventCount(ag.ID, "effect_delivered") != 1 {
		t.Fatal("want one effect_queued and one effect_delivered event")
	}
}

// (b) A fenced phase wrote nothing, so it promised nothing: no row, no
// delivery. The re-run stages again and the effect happens once.
func TestOutbox_FencedPhaseLeavesNoIntent(t *testing.T) {
	rec := &recorder{}
	r, _ := effectRig(t, rec, nil, fakellm.Script(writeThenNotify))
	r.defineAllowing("a", []string{"countWrite", "notify"}, []string{"notify"})
	ag := r.start("a", "go")
	ctx := context.Background()
	if out, err := r.eng.runPhase(ctx, nil, ag.ID, true); err != nil || out != outContinue {
		t.Fatalf("think = %v, %v", out, err)
	}
	r.eng.hooks.beforeCommit = func(ctx context.Context, id string) {
		r.eng.hooks.beforeCommit = nil
		if _, err := r.pool.Exec(ctx, `UPDATE agents SET epoch = epoch + 1, version = version + 1 WHERE id = $1`, id); err != nil {
			t.Error(err)
		}
	}
	if out, err := r.eng.runPhase(ctx, nil, ag.ID, false); err != nil || out != outFenced {
		t.Fatalf("fenced act = %v, %v; want outFenced", out, err)
	}
	if n := len(r.outbox(ag.ID)); n != 0 {
		t.Fatalf("outbox rows after a fenced phase = %d, want 0", n)
	}
	if n := r.callRows(ag.ID, "notify"); n != 0 {
		t.Fatalf("pack_calls rows for notify after a fenced phase = %d, want 0: the retry would be answered from the cache and the effect lost", n)
	}
	// The re-run is the worker's: the agent's job is still queued, and a
	// direct runPhase here would race it and lose to the fence.
	r.run()
	r.waitStatus(ag.ID, StatusCompleted, wait)
	r.waitOutbox(ag.ID, "delivered")
	if n := rec.count(); n != 1 {
		t.Fatalf("deliveries = %d, want exactly 1", n)
	}
}

// (c) The same for a commit that fails after the steps were flushed: the
// transaction rolls back, and with it the cache record of the effect.
func TestOutbox_FailedCommitIsStagedAgain(t *testing.T) {
	rec := &recorder{}
	r, _ := effectRig(t, rec, nil, fakellm.Script(writeThenNotify))
	r.defineAllowing("a", []string{"countWrite", "notify"}, []string{"notify"})
	ag := r.start("a", "go")
	ctx := context.Background()
	if out, err := r.eng.runPhase(ctx, nil, ag.ID, true); err != nil || out != outContinue {
		t.Fatalf("think = %v, %v", out, err)
	}
	r.eng.hooks.afterFlush = func() error {
		r.eng.hooks.afterFlush = nil
		return errors.New("injected flush failure")
	}
	if out, err := r.eng.runPhase(ctx, nil, ag.ID, false); err == nil || out != outRetry {
		t.Fatalf("failing act = %v, %v; want outRetry with an error", out, err)
	}
	if n := r.callRows(ag.ID, "notify") + len(r.outbox(ag.ID)); n != 0 {
		t.Fatalf("a rolled-back phase left %d notify rows (cache + outbox), want 0", n)
	}
	// The re-run is the worker's: the agent's job is still queued, and a
	// direct runPhase here would race it and lose to the fence.
	r.run()
	r.waitStatus(ag.ID, StatusCompleted, wait)
	r.waitOutbox(ag.ID, "delivered")
	if n := rec.count(); n != 1 {
		t.Fatalf("deliveries = %d, want exactly 1", n)
	}
}

// (d) A receiver that fails twice is tried again under the same key.
func TestOutbox_RetriesUnderTheSameKey(t *testing.T) {
	rec := &recorder{fail: func(attempt int) error {
		if attempt < 3 {
			return fmt.Errorf("mail server busy (attempt %d)", attempt)
		}
		return nil
	}}
	r, _ := effectRig(t, rec, nil, fakellm.Script(writeThenNotify))
	r.defineAllowing("a", []string{"countWrite", "notify"}, []string{"notify"})
	ag := r.start("a", "go")
	r.run()
	row := r.waitOutbox(ag.ID, "delivered")
	if row.Attempts != 3 {
		t.Fatalf("attempts = %d, want 3", row.Attempts)
	}
	got := rec.deliveries()
	if len(got) != 3 || got[0].Key != got[1].Key || got[1].Key != got[2].Key {
		t.Fatalf("deliveries = %+v, want three under one key", got)
	}
	if got[2].Attempt != 3 {
		t.Fatalf("last attempt = %d, want 3", got[2].Attempt)
	}
}

// (e) Permanent ends the delivery at once and tells the feed.
func TestOutbox_PermanentErrorFails(t *testing.T) {
	rec := &recorder{fail: func(int) error { return Permanent(errors.New("no such mailbox")) }}
	r, _ := effectRig(t, rec, nil, fakellm.Script(writeThenNotify))
	r.defineAllowing("a", []string{"countWrite", "notify"}, []string{"notify"})
	ag := r.start("a", "go")
	r.run()
	row := r.waitOutbox(ag.ID, "failed")
	if !strings.Contains(row.Err, "no such mailbox") || row.Attempts != 1 {
		t.Fatalf("row = %+v, want failed after one attempt with the error", row)
	}
	eventually(t, "the effect_failed event", wait, func() bool { return r.eventCount(ag.ID, "effect_failed") == 1 })
	time.Sleep(200 * time.Millisecond)
	if n := rec.count(); n != 1 {
		t.Fatalf("deliveries = %d, want 1: a permanent failure is not retried", n)
	}
}

// The last attempt fails the row too, without a Permanent.
func TestOutbox_LastAttemptFails(t *testing.T) {
	rec := &recorder{fail: func(int) error { return errors.New("down") }}
	r, _ := effectRig(t, rec, nil, fakellm.Script(writeThenNotify))
	ef := notifyEffect(rec)
	ef.MaxAttempts = 2
	r.eng.opts.Effects["notify"] = ef
	r.defineAllowing("a", []string{"countWrite", "notify"}, []string{"notify"})
	ag := r.start("a", "go")
	r.run()
	row := r.waitOutbox(ag.ID, "failed")
	if row.Attempts != 2 || rec.count() != 2 {
		t.Fatalf("attempts = %d, deliveries = %d, want 2 and 2", row.Attempts, rec.count())
	}
}

// (f) A hard kill takes back what was promised and not yet delivered; a soft
// kill lets it go. The agent sleeps after queueing, so it is alive to be
// killed, and no worker runs until the kill is in, so the delivery cannot win.
func TestOutbox_KillCancelsPendingOnlyWhenHard(t *testing.T) {
	for _, hard := range []bool{true, false} {
		t.Run(fmt.Sprintf("hard=%v", hard), func(t *testing.T) {
			rec := &recorder{}
			r, _ := effectRig(t, rec, nil, fakellm.Script(`notify("bob@x"); sleep(3600000); answer("up")`))
			r.defineAllowing("a", []string{"notify"}, []string{"notify"})
			ag := r.start("a", "go")
			ctx := context.Background()
			if out, err := r.eng.runPhase(ctx, nil, ag.ID, true); err != nil || out != outContinue {
				t.Fatalf("think = %v, %v", out, err)
			}
			if out, err := r.eng.runPhase(ctx, nil, ag.ID, false); err != nil || out != outFinished {
				t.Fatalf("act = %v, %v", out, err)
			}
			if rows := r.outbox(ag.ID); len(rows) != 1 || rows[0].Status != "pending" {
				t.Fatalf("outbox after the phase = %+v, want one pending row", rows)
			}
			if err := r.eng.Kill(ctx, r.tenant.ID, ag.ID, hard); err != nil {
				t.Fatal(err)
			}
			r.run()
			if hard {
				if got := r.outbox(ag.ID)[0].Status; got != "cancelled" {
					t.Fatalf("status after a hard kill = %s, want cancelled", got)
				}
				if n := r.count(`SELECT count(*) FROM river_job WHERE kind = 'outbox_effect' AND state = 'cancelled'`); n != 1 {
					t.Fatalf("cancelled outbox jobs = %d, want 1: the kill cancels the job with the row", n)
				}
				time.Sleep(300 * time.Millisecond)
				if n := rec.count(); n != 0 {
					t.Fatalf("deliveries after a hard kill = %d, want 0", n)
				}
				return
			}
			r.waitOutbox(ag.ID, "delivered")
			if n := rec.count(); n != 1 {
				t.Fatalf("deliveries after a soft kill = %d, want 1", n)
			}
		})
	}
}

// (g) A non-allowlisted Irreversible effect waits for a person like any
// other call, and is delivered once after the yes.
func TestOutbox_ApprovedEffectIsDeliveredOnce(t *testing.T) {
	rec := &recorder{}
	r, _ := effectRig(t, rec, nil, fakellm.Script(writeThenNotify))
	r.defineAllowing("a", []string{"countWrite", "notify"}, nil)
	ag := r.start("a", "go")
	r.run()
	ap := r.waitApproval("pending")
	if ap.Func != "notify" {
		t.Fatalf("approval for %s, want notify", ap.Func)
	}
	if rec.count() != 0 || len(r.outbox(ag.ID)) != 0 {
		t.Fatal("nothing may be queued before the approval")
	}
	if err := r.eng.Decide(context.Background(), r.tenant.ID, ap.ID, Decision{Approve: true, Actor: Actor{Name: "alice", Admin: true}}); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(ag.ID, StatusCompleted, wait)
	r.waitOutbox(ag.ID, "delivered")
	if n := rec.count(); n != 1 {
		t.Fatalf("deliveries = %d, want 1", n)
	}
}

// An effect whose Validate refuses never reaches the queue, and the script
// is told why.
func TestOutbox_ValidateRunsBeforeStaging(t *testing.T) {
	rec := &recorder{}
	r, _ := effectRig(t, rec, func(o *Options) {
		ef := notifyEffect(rec)
		ef.Validate = func(c sandbox.Call) error {
			if !strings.Contains(c.String(0), "@") {
				return errors.New("notify: to must be an email address")
			}
			return nil
		}
		o.Effects["notify"] = ef
	}, fakellm.Script(`try { notify("nobody") } catch (e) { answer(String(e.message)) }`))
	r.defineAllowing("a", []string{"notify"}, []string{"notify"})
	ag := r.start("a", "go")
	r.run()
	r.waitStatus(ag.ID, StatusCompleted, wait)
	steps := r.steps(ag.ID)
	if last := steps[len(steps)-1]; !strings.Contains(last.Content, "email address") {
		t.Fatalf("answer = %q", last.Content)
	}
	if len(r.outbox(ag.ID)) != 0 || rec.count() != 0 {
		t.Fatal("a refused call must not be queued")
	}
}

func TestNewRejectsBadEffects(t *testing.T) {
	pool, _ := newRigParts(t)
	ok := Effect{Class: sandbox.Irreversible, Deliver: func(context.Context, Delivery) error { return nil }}
	for name, effs := range map[string]map[string]Effect{
		"class":   {"x": {Class: sandbox.Read, Deliver: ok.Deliver}},
		"deliver": {"x": {Class: sandbox.External}},
		"name":    {"not a name": ok},
		"attempt": {"x": {Class: sandbox.External, Deliver: ok.Deliver, MaxAttempts: -1}},
	} {
		if _, err := New(Options{Pool: pool, Effects: effs}); err == nil {
			t.Errorf("%s: New accepted %+v", name, effs)
		}
	}
	if _, err := New(Options{Pool: pool, Effects: map[string]Effect{"x": ok}}); err != nil {
		t.Errorf("a valid effect was refused: %v", err)
	}
}

// A row whose job River discarded (the worker died on the last attempt) is
// offered again by the sweep, once; a row with a live job is left alone, and
// one that is out of attempts fails instead of being retried.
func TestOutbox_SweepReoffersRowsWithoutAJob(t *testing.T) {
	rec := &recorder{}
	r, _ := effectRig(t, rec, nil, fakellm.Script(`answer("x")`))
	r.defineAllowing("a", []string{"notify"}, []string{"notify"})
	ag := r.start("a", "go")
	ctx := context.Background()
	insert := func(idx, attempts int, age string) string {
		var id string
		if err := r.pool.QueryRow(ctx,
			`INSERT INTO outbox (tenant_id, agent_id, script_seq, call_index, name, args, idem_key, status, attempts, created_at)
			 VALUES ($1, $2, 1, $3, 'notify', '["bob@x"]', $4, 'pending', $5, now() - $6::interval) RETURNING id::text`,
			r.tenant.ID, ag.ID, idx, fmt.Sprintf("%s:1:%d", ag.ID, idx), attempts, age).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	jobs := func() int { return r.count(`SELECT count(*) FROM river_job WHERE kind = 'outbox_effect'`) }

	insert(0, 0, "1 second")
	if n, err := r.eng.sweepOutbox(ctx); err != nil || n != 0 {
		t.Fatalf("sweep inside the grace period = %d, %v; want 0", n, err)
	}
	insert(1, 0, "1 hour")
	exhausted := insert(2, defaultEffectAttempts, "1 hour")
	if n, err := r.eng.sweepOutbox(ctx); err != nil || n != 1 {
		t.Fatalf("sweep = %d, %v; want 1 re-offered", n, err)
	}
	if n, err := r.eng.sweepOutbox(ctx); err != nil || n != 0 || jobs() != 1 {
		t.Fatalf("second sweep = %d, %v with %d jobs; want 0 and 1", n, err, jobs())
	}
	// The sweep's own filter would hide a missing uniqueness, so offer the
	// same row to River twice: the second insert must be skipped as a duplicate.
	var live string
	if err := r.pool.QueryRow(ctx, `SELECT args->>'effect_id' FROM river_job WHERE kind = 'outbox_effect'`).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if err := r.eng.withTx(ctx, func(tx pgx.Tx) error {
		res, err := r.eng.river.InsertTx(ctx, tx, OutboxArgs{EffectID: live}, outboxInsertOpts(3))
		if err != nil {
			return err
		}
		if !res.UniqueSkippedAsDuplicate {
			t.Error("a second job for a row that has a live one was inserted: outbox jobs are not unique")
		}
		return nil
	}); err != nil || jobs() != 1 {
		t.Fatalf("direct insert: %v, %d jobs; want 1", err, jobs())
	}
	var status string
	if err := r.pool.QueryRow(ctx, `SELECT status FROM outbox WHERE id = $1`, exhausted).Scan(&status); err != nil || status != "failed" {
		t.Fatalf("exhausted row = %q (%v), want failed", status, err)
	}
	if r.eventCount(ag.ID, "effect_failed") != 1 {
		t.Fatal("want one effect_failed event for the exhausted row")
	}
	r.run()
	eventually(t, "the re-offered row to be delivered", wait, func() bool {
		return r.count(`SELECT count(*) FROM outbox WHERE status = 'delivered'`) == 1
	})
	time.Sleep(200 * time.Millisecond)
	if n := rec.count(); n != 1 {
		t.Fatalf("deliveries = %d, want exactly 1", n)
	}
}

// (1) A committed intent that a re-run contradicts is not delivered as if it
// matched: the receipt the script got names a call whose row says another.
// The phase must not commit, and a retry would diverge the same way, so the
// agent fails with the reason.
func TestOutbox_DivergedIntentFailsTheAgent(t *testing.T) {
	rec := &recorder{}
	r, _ := effectRig(t, rec, nil, fakellm.Script(`var r = notify("bob@x"); answer(r.status)`))
	r.defineAllowing("a", []string{"notify"}, []string{"notify"})
	ag := r.start("a", "go")
	ctx := context.Background()
	if out, err := r.eng.runPhase(ctx, nil, ag.ID, true); err != nil || out != outContinue {
		t.Fatalf("think = %v, %v", out, err)
	}
	var seq int64
	if err := r.pool.QueryRow(ctx, `SELECT max(seq) FROM steps WHERE session_id = $1 AND step_type = 'execute_js'`, ag.ID).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx,
		`INSERT INTO outbox (tenant_id, agent_id, script_seq, call_index, name, args, idem_key, status)
		 VALUES ($1, $2, $3, 0, 'notify', '["other@x"]', $4, 'pending')`,
		r.tenant.ID, ag.ID, seq, effectKey(ag.ID, seq, 0)); err != nil {
		t.Fatal(err)
	}
	if out, err := r.eng.runPhase(ctx, nil, ag.ID, false); err != nil || out != outFinished {
		t.Fatalf("act = %v, %v; want outFinished (the agent is failed, not retried)", out, err)
	}
	got := r.agent(ag.ID)
	if got.Status != StatusFailed || !strings.Contains(got.Failure, "diverged") || !strings.Contains(got.Failure, fmt.Sprint(seq)) {
		t.Fatalf("agent = %s %q, want failed with a divergence reason naming the step", got.Status, got.Failure)
	}
	if n := r.callRows(ag.ID, "notify"); n != 0 {
		t.Fatalf("notify cache rows = %d, want 0: the phase did not commit", n)
	}
}

// An identical re-staging of a committed intent is not a divergence.
func TestOutbox_SameIntentAgainIsQuiet(t *testing.T) {
	rec := &recorder{}
	r, _ := effectRig(t, rec, nil, fakellm.Script(`var r = notify("bob@x"); answer(r.status)`))
	r.defineAllowing("a", []string{"notify"}, []string{"notify"})
	ag := r.start("a", "go")
	ctx := context.Background()
	if out, err := r.eng.runPhase(ctx, nil, ag.ID, true); err != nil || out != outContinue {
		t.Fatalf("think = %v, %v", out, err)
	}
	var seq int64
	if err := r.pool.QueryRow(ctx, `SELECT max(seq) FROM steps WHERE session_id = $1 AND step_type = 'execute_js'`, ag.ID).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx,
		`INSERT INTO outbox (tenant_id, agent_id, script_seq, call_index, name, args, idem_key, status)
		 VALUES ($1, $2, $3, 0, 'notify', '[ "bob@x" ]', $4, 'delivered')`,
		r.tenant.ID, ag.ID, seq, effectKey(ag.ID, seq, 0)); err != nil {
		t.Fatal(err)
	}
	if out, err := r.eng.runPhase(ctx, nil, ag.ID, false); err != nil || out != outFinished {
		t.Fatalf("act = %v, %v", out, err)
	}
	if got := r.agent(ag.ID); got.Status != StatusCompleted {
		t.Fatalf("agent = %s %q, want completed", got.Status, got.Failure)
	}
}

// (2) A delivery that was already in progress when the kill committed cannot
// be recalled; the row must say what happened.
func TestOutbox_DeliveryInFlightDuringHardKillIsRecorded(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	rec := &recorder{fail: func(int) error {
		close(started)
		<-release
		return nil
	}}
	r, _ := effectRig(t, rec, nil, fakellm.Script(`notify("bob@x"); sleep(3600000); answer("up")`))
	r.defineAllowing("a", []string{"notify"}, []string{"notify"})
	ag := r.start("a", "go")
	ctx := context.Background()
	if out, err := r.eng.runPhase(ctx, nil, ag.ID, true); err != nil || out != outContinue {
		t.Fatalf("think = %v, %v", out, err)
	}
	if out, err := r.eng.runPhase(ctx, nil, ag.ID, false); err != nil || out != outFinished {
		t.Fatalf("act = %v, %v", out, err)
	}
	r.run()
	select {
	case <-started:
	case <-time.After(wait):
		t.Fatal("delivery never started")
	}
	if err := r.eng.Kill(ctx, r.tenant.ID, ag.ID, true); err != nil {
		t.Fatal(err)
	}
	if got := r.outbox(ag.ID)[0].Status; got != "cancelled" {
		t.Fatalf("status after the kill = %s, want cancelled", got)
	}
	close(release)
	row := r.waitOutbox(ag.ID, "delivered")
	if row.Attempts != 1 || r.eventCount(ag.ID, "effect_delivered") != 1 {
		t.Fatalf("row = %+v, delivered events = %d; want the delivery recorded once", row, r.eventCount(ag.ID, "effect_delivered"))
	}
}

// (3) A delivery must be able to finish inside River's own job timeout.
// (4) A name that is already something else is refused.
func TestNewRefusesEffectsThatCannotWork(t *testing.T) {
	pool, _ := newRigParts(t)
	ef := Effect{Class: sandbox.Irreversible, Deliver: func(context.Context, Delivery) error { return nil }}
	if _, err := New(Options{Pool: pool, Effects: map[string]Effect{"x": ef}, EffectTimeout: time.Hour}); err == nil {
		t.Error("EffectTimeout above JobTimeout was accepted")
	}
	for _, name := range []string{"sleep", "input", "require", "markdown", "http", "fetch", "ai", "answer", "state", "console"} {
		if _, err := New(Options{Pool: pool, Effects: map[string]Effect{name: ef}}); err == nil {
			t.Errorf("an effect named %q was accepted", name)
		}
	}
}

// (6) The headline case: the script queues, then waits for a person at a later
// call. The queueing commits with the suspension; the re-run after the yes
// gets the same receipt from the cache and queues nothing again.
func TestOutbox_EffectSurvivesALaterSuspension(t *testing.T) {
	rec := &recorder{}
	r, f := effectRig(t, rec, nil, fakellm.Script(`var r = notify("bob@x"); countSend("x"); answer(r.id)`))
	r.defineAllowing("a", []string{"notify", "countSend"}, []string{"notify"})
	ag := r.start("a", "go")
	r.run()
	ap := r.waitApproval("pending")
	if ap.Func != "countSend" {
		t.Fatalf("approval for %s, want countSend", ap.Func)
	}
	row := r.waitOutbox(ag.ID, "delivered")
	if err := r.eng.Decide(context.Background(), r.tenant.ID, ap.ID, Decision{Approve: true, Actor: Actor{Name: "alice", Admin: true}}); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(ag.ID, StatusCompleted, wait)
	time.Sleep(300 * time.Millisecond)
	if n := len(r.outbox(ag.ID)); n != 1 || r.eventCount(ag.ID, "effect_queued") != 1 || rec.count() != 1 || f.sent.Load() != 1 {
		t.Fatalf("rows=%d queued events=%d deliveries=%d sends=%d; want 1 each", n, r.eventCount(ag.ID, "effect_queued"), rec.count(), f.sent.Load())
	}
	steps := r.steps(ag.ID)
	if last := steps[len(steps)-1]; last.Content != row.Key {
		t.Fatalf("answer = %q, want the receipt id %q replayed from the cache", last.Content, row.Key)
	}
}
