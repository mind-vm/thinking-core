package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// triggerClock is the engine's time in these tests: a slot is decided against
// it, so a day passes by setting it.
type triggerClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *triggerClock) now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *triggerClock) set(t time.Time) { c.mu.Lock(); c.t = t; c.mu.Unlock() }

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func newTriggerRig(t *testing.T) (*rig, *triggerClock) {
	t.Helper()
	clk := &triggerClock{t: t0}
	r := newRig(t, func(o *Options) { o.Now = clk.now })
	return r, clk
}

const triggerCode = `stage("go"); return input;`

func (r *rig) publishTriggers(id string, cron ...CronTrigger) Definition {
	r.t.Helper()
	d, err := r.eng.PutDefinition(context.Background(), r.tenant.ID, Definition{ID: id, Kind: KindWorkflow, Code: triggerCode, Triggers: Triggers{Cron: cron}})
	if err != nil {
		r.t.Fatal(err)
	}
	return d
}

func (r *rig) fire(e *Engine, at time.Time) int {
	r.t.Helper()
	n, err := e.fireDueTriggers(context.Background(), at)
	if err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *rig) triggerState(def, name string) TriggerState {
	r.t.Helper()
	ts, err := r.eng.Triggers(context.Background(), r.tenant.ID, def)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, s := range ts {
		if s.Name == name {
			return s
		}
	}
	r.t.Fatalf("no trigger %s of %s", name, def)
	return TriggerState{}
}

func TestTriggers_PublishArmsTheNextSlotFromNow(t *testing.T) {
	r, _ := newTriggerRig(t)
	r.publishTriggers("w", CronTrigger{Name: "nightly", Schedule: "30 3 * * *", Input: json.RawMessage(`{"k":1}`)})
	s := r.triggerState("w", "nightly")
	if want := time.Date(2026, 1, 1, 3, 30, 0, 0, time.UTC); !s.NextFireAt.Equal(want) {
		t.Errorf("next = %s, want %s", s.NextFireAt, want)
	}
	if s.SourceVersion != 1 || s.Overlap != "skip" || s.Missed != "once" || string(s.Input) != `{"k":1}` {
		t.Errorf("state = %+v", s)
	}
	if d, err := r.eng.GetDefinition(context.Background(), r.tenant.ID, "w", 0); err != nil || len(d.Triggers.Cron) != 1 || d.Triggers.Cron[0].Name != "nightly" {
		t.Errorf("the version does not carry its triggers: %+v %v", d.Triggers, err)
	}
}

func TestTriggers_FireOnceWhenTwoEnginesTickAtOnce(t *testing.T) {
	r, _ := newTriggerRig(t)
	other := newEngine(t, r.pool, r.llm, func(o *Options) { o.Now = func() time.Time { return t0 } })
	const defs, perDef = 3, 10
	for d := 0; d < defs; d++ {
		var cs []CronTrigger
		for i := 0; i < perDef; i++ {
			cs = append(cs, CronTrigger{Name: fmt.Sprintf("t%d", i), Schedule: "0 * * * *", Overlap: "allow"})
		}
		r.publishTriggers(fmt.Sprintf("w%d", d), cs...)
	}
	const rounds = 4
	for round := 1; round <= rounds; round++ {
		at := t0.Add(time.Duration(round) * time.Hour)
		var wg sync.WaitGroup
		var total [2]int
		for i, e := range []*Engine{r.eng, other} {
			wg.Add(1)
			go func() { defer wg.Done(); total[i] = r.fire(e, at) }()
		}
		wg.Wait()
		if total[0]+total[1] != defs*perDef {
			t.Fatalf("round %d: the engines acted on %d+%d triggers, want %d between them", round, total[0], total[1], defs*perDef)
		}
	}
	if n := r.count(`SELECT count(*) FROM agents`); n != defs*perDef*rounds {
		t.Errorf("%d instances, want exactly %d: one per trigger per slot", n, defs*perDef*rounds)
	}
	if n := r.count(`SELECT count(*) FROM trigger_runs WHERE status = 'started'`); n != defs*perDef*rounds {
		t.Errorf("%d started runs, want %d", n, defs*perDef*rounds)
	}
	if n := r.count(`SELECT count(*) FROM (SELECT slot, trigger_id FROM trigger_runs GROUP BY 1, 2 HAVING count(*) > 1) d`); n != 0 {
		t.Errorf("%d slots were recorded twice", n)
	}
}

func TestTriggers_ASlotStartsTheSameInstanceIfReplayed(t *testing.T) {
	r, _ := newTriggerRig(t)
	r.publishTriggers("w", CronTrigger{Name: "a", Schedule: "0 * * * *", Overlap: "allow"})
	at := t0.Add(time.Hour)
	r.fire(r.eng, at)
	var inst string
	if err := r.pool.QueryRow(context.Background(), `SELECT instance_id::text FROM trigger_runs`).Scan(&inst); err != nil {
		t.Fatal(err)
	}
	// Rewind the schedule and drop the record, as a lost write would: the
	// slot is decided again and must land on the agent it already started.
	for _, q := range []string{`DELETE FROM trigger_runs`, `UPDATE cron_triggers SET next_fire_at = $1`} {
		var args []any
		if strings.Contains(q, "UPDATE") {
			args = append(args, at)
		}
		if _, err := r.pool.Exec(context.Background(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	r.fire(r.eng, at)
	if n := r.count(`SELECT count(*) FROM agents`); n != 1 {
		t.Fatalf("%d instances after the slot was decided twice, want 1", n)
	}
	if n := r.count(`SELECT count(*) FROM agents WHERE id = $1`, inst); n != 1 {
		t.Errorf("the replay started another instance than %s", inst)
	}
}

func TestTriggers_MissedOnceStartsOneInstanceForManySlots(t *testing.T) {
	r, _ := newTriggerRig(t)
	r.publishTriggers("w", CronTrigger{Name: "daily", Schedule: "0 3 * * *", Input: json.RawMessage(`{"report":"x"}`)})
	// Nothing ticked for three days: slots on day 1, 2 and 3 at 03:00.
	at := t0.Add(3*24*time.Hour + time.Hour)
	if n := r.fire(r.eng, at); n != 1 {
		t.Fatalf("acted on %d triggers, want 1", n)
	}
	if n := r.count(`SELECT count(*) FROM agents`); n != 1 {
		t.Fatalf("%d instances, want one for all the missed slots", n)
	}
	s := r.triggerState("w", "daily")
	if len(s.Runs) != 1 || s.Runs[0].Status != RunStarted || s.Runs[0].Missed != 2 {
		t.Fatalf("runs = %+v, want one start with missed=2", s.Runs)
	}
	if want := time.Date(2026, 1, 4, 3, 0, 0, 0, time.UTC); !s.NextFireAt.Equal(want) || !s.Runs[0].Slot.Equal(time.Date(2026, 1, 4, 3, 0, 0, 0, time.UTC).Add(-24*time.Hour)) {
		t.Errorf("slot %s, next %s: the latest slot starts and the schedule moves past now", s.Runs[0].Slot, s.NextFireAt)
	}
	if s.LastInstanceID != s.Runs[0].InstanceID || s.LastInstanceID == "" {
		t.Errorf("last instance %q, run instance %q", s.LastInstanceID, s.Runs[0].InstanceID)
	}
	// The trigger is trusted input: an ordinary start, the first message is the input.
	var body string
	if err := r.pool.QueryRow(context.Background(), `SELECT body FROM agent_inbox`).Scan(&body); err != nil || body != `{"report":"x"}` {
		t.Errorf("first message = %q, %v", body, err)
	}
	if n := r.count(`SELECT count(*) FROM agents WHERE foreign_input IS NOT NULL`); n != 0 {
		t.Error("a trigger's input was stored as foreign")
	}
}

func TestTriggers_MissedSkipStartsNothingAndSaysSo(t *testing.T) {
	r, _ := newTriggerRig(t)
	r.publishTriggers("w",
		CronTrigger{Name: "daily", Schedule: "0 3 * * *", Missed: "skip"},
		CronTrigger{Name: "hourly", Schedule: "0 * * * *", Missed: "skip"})
	r.fire(r.eng, t0.Add(3*24*time.Hour+time.Hour+30*time.Minute))
	if n := r.count(`SELECT count(*) FROM agents`); n != 0 {
		t.Fatalf("%d instances, want none: both lost their slots", n)
	}
	s := r.triggerState("w", "daily")
	if len(s.Runs) != 1 || s.Runs[0].Status != RunMissed || s.Runs[0].Missed != 3 {
		t.Errorf("runs = %+v, want one missed run standing for 3 slots", s.Runs)
	}
	// A slot that is on time is not a missed one, even with missed=skip.
	r.fire(r.eng, time.Date(2026, 1, 5, 3, 0, 20, 0, time.UTC))
	if n := r.count(`SELECT count(*) FROM agents`); n != 2 {
		t.Errorf("%d instances, want both triggers' on-time slots started", n)
	}
}

func TestTriggers_Overlap(t *testing.T) {
	r, _ := newTriggerRig(t)
	r.publishTriggers("w",
		CronTrigger{Name: "skipper", Schedule: "* * * * *"},
		CronTrigger{Name: "allower", Schedule: "* * * * *", Overlap: "allow"})
	r.fire(r.eng, t0.Add(time.Minute))
	r.fire(r.eng, t0.Add(2*time.Minute))
	if st := r.triggerState("w", "skipper"); len(st.Runs) != 2 || st.Runs[0].Status != RunSkippedOverlap || st.Runs[1].Status != RunStarted ||
		!strings.Contains(st.Runs[0].Reason, "still") || st.Runs[0].InstanceID != st.Runs[1].InstanceID {
		t.Errorf("skipper runs = %+v, want a start then a skip that names the running instance", st.Runs)
	}
	if st := r.triggerState("w", "allower"); len(st.Runs) != 2 || st.Runs[0].Status != RunStarted || st.Runs[1].Status != RunStarted {
		t.Errorf("allower runs = %+v, want two starts", st.Runs)
	}
	if n := r.count(`SELECT count(*) FROM agents`); n != 3 {
		t.Fatalf("%d instances, want 3", n)
	}
	// Once the instance has ended the next slot starts again.
	if _, err := r.pool.Exec(context.Background(), `UPDATE agents SET status = 'completed'`); err != nil {
		t.Fatal(err)
	}
	r.fire(r.eng, t0.Add(3*time.Minute))
	if st := r.triggerState("w", "skipper"); st.Runs[0].Status != RunStarted {
		t.Errorf("skipper after its instance ended: %+v", st.Runs[0])
	}
}

func TestTriggers_ARetiredVersionIsRefusedAndRepublishRearms(t *testing.T) {
	r, _ := newTriggerRig(t)
	r.publishTriggers("w", CronTrigger{Name: "a", Schedule: "0 * * * *", Overlap: "allow"})
	if _, err := r.eng.KillVersion(context.Background(), r.tenant.ID, "w", 1, false); err != nil {
		t.Fatal(err)
	}
	r.fire(r.eng, t0.Add(time.Hour))
	s := r.triggerState("w", "a")
	if len(s.Runs) != 1 || s.Runs[0].Status != RunRefused || !strings.Contains(s.Runs[0].Reason, "killed") || !strings.Contains(s.Runs[0].Reason, "publish a new version") {
		t.Fatalf("runs = %+v, want one refusal that says why and what to do", s.Runs)
	}
	if n := r.count(`SELECT count(*) FROM agents`); n != 0 {
		t.Fatalf("%d instances started from a killed version", n)
	}
	// The slot was decided, so the trigger is not stuck retrying it.
	if want := t0.Add(2 * time.Hour); !s.NextFireAt.Equal(want) {
		t.Errorf("next = %s, want %s", s.NextFireAt, want)
	}
	r.publishTriggers("w", CronTrigger{Name: "a", Schedule: "0 * * * *", Overlap: "allow"})
	after := r.triggerState("w", "a")
	if after.SourceVersion != 2 || !after.NextFireAt.Equal(s.NextFireAt) {
		t.Fatalf("after republish: version %d next %s, want version 2 and next kept (%s)", after.SourceVersion, after.NextFireAt, s.NextFireAt)
	}
	r.fire(r.eng, t0.Add(2*time.Hour))
	if n := r.count(`SELECT count(*) FROM agents WHERE definition_version = 2`); n != 1 {
		t.Errorf("%d instances of version 2, want the re-armed trigger to start one", n)
	}
}

func TestTriggers_RepublishKeepsOrMovesTheSlot(t *testing.T) {
	clk := &triggerClock{t: t0}
	r := newRig(t, func(o *Options) { o.Now = clk.now })
	r.publishTriggers("w",
		CronTrigger{Name: "same", Schedule: "0 3 * * *"},
		CronTrigger{Name: "moved", Schedule: "0 3 * * *"},
		CronTrigger{Name: "gone", Schedule: "0 3 * * *"})
	before := r.triggerState("w", "same").NextFireAt
	// Later in the day: a schedule recomputed from now would not change here,
	// but one that changed would, and the old one must not be recomputed.
	// (Before 03:00: a slot that is already due is kept, see the test below.)
	clk.set(t0.Add(2 * time.Hour))
	r.publishTriggers("w",
		CronTrigger{Name: "same", Schedule: "0 3 * * *", Input: json.RawMessage(`1`)},
		CronTrigger{Name: "moved", Schedule: "0 9 * * *"})
	same := r.triggerState("w", "same")
	if !same.NextFireAt.Equal(before) || same.SourceVersion != 2 || string(same.Input) != "1" {
		t.Errorf("unchanged schedule: next %s (was %s), version %d, input %s", same.NextFireAt, before, same.SourceVersion, same.Input)
	}
	if mv := r.triggerState("w", "moved"); !mv.NextFireAt.Equal(time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("changed schedule next = %s, want 09:00 today", mv.NextFireAt)
	}
	ts, _ := r.eng.Triggers(context.Background(), r.tenant.ID, "w")
	if len(ts) != 2 {
		t.Errorf("%d triggers, want the one that was dropped gone", len(ts))
	}
	// A version with no triggers removes them all.
	r.define("w2", nil, Limits{})
	r.publishTriggers("w")
	if ts, _ := r.eng.Triggers(context.Background(), r.tenant.ID, "w"); len(ts) != 0 {
		t.Errorf("%d triggers left after a publish without any", len(ts))
	}
}

func TestTriggers_RefusedAtPublish(t *testing.T) {
	r, _ := newTriggerRig(t)
	_, err := r.eng.PutDefinition(context.Background(), r.tenant.ID, Definition{ID: "a", Model: "m",
		Triggers: Triggers{Cron: []CronTrigger{{Name: "x", Schedule: "@daily"}}}})
	if err == nil || !strings.Contains(err.Error(), "belong to a workflow") {
		t.Errorf("an agent with triggers: %v", err)
	}
	if _, err := r.eng.PutDefinition(context.Background(), r.tenant.ID, Definition{ID: "w", Kind: KindWorkflow, Code: triggerCode,
		Triggers: Triggers{Cron: []CronTrigger{{Name: "x", Schedule: "CRON_TZ=UTC @daily"}}}}); err == nil {
		t.Error("CRON_TZ was accepted")
	}
	if n := r.count(`SELECT count(*) FROM definitions`); n != 0 {
		t.Errorf("%d definitions stored from refused publishes", n)
	}
}

func TestTriggers_PeriodicJobRunsOnStart(t *testing.T) {
	r, clk := newTriggerRig(t)
	r.publishTriggers("w", CronTrigger{Name: "a", Schedule: "0 * * * *"})
	clk.set(t0.Add(time.Hour))
	r.run()
	eventually(t, "the tick that runs on start to start the due slot", wait, func() bool {
		return r.count(`SELECT count(*) FROM trigger_runs WHERE status = 'started'`) == 1
	})
	// Its own queue, so a backlog of phases cannot make a slot late.
	if n := r.count(`SELECT count(*) FROM river_job WHERE kind = 'trigger_tick' AND queue = 'triggers'`); n < 1 {
		t.Errorf("the tick did not run in its own queue (%d jobs)", n)
	}
}

// More slots passed than the engine counts: still one start, for the latest.
func TestTriggers_MissedOncePastTheCountStartsOnlyTheLatest(t *testing.T) {
	r, _ := newTriggerRig(t)
	r.publishTriggers("w", CronTrigger{Name: "m", Schedule: "* * * * *", Overlap: "allow"})
	at := t0.Add(8 * 24 * time.Hour) // 11520 slots
	r.fire(r.eng, at)
	if n := r.count(`SELECT count(*) FROM agents`); n != 1 {
		t.Fatalf("%d instances after an 8 day outage, want exactly 1", n)
	}
	s := r.triggerState("w", "m")
	if len(s.Runs) != 1 || !s.Runs[0].Slot.Equal(at) || s.Runs[0].Missed < maxSlotsCounted {
		t.Errorf("runs = %+v, want one start of the latest slot %s standing for at least %d", s.Runs, at, maxSlotsCounted)
	}
	if want := at.Add(time.Minute); !s.NextFireAt.Equal(want) {
		t.Errorf("next = %s, want %s", s.NextFireAt, want)
	}
	// And the next tick has nothing stale left to start.
	r.fire(r.eng, at.Add(time.Minute))
	if n := r.count(`SELECT count(*) FROM agents`); n != 2 {
		t.Errorf("%d instances after the next minute, want 2", n)
	}
}

// A slot that is due but has not been ticked yet survives a republish that
// rewrites the schedule's text.
func TestTriggers_RepublishWithAChangedScheduleKeepsADueSlot(t *testing.T) {
	r, clk := newTriggerRig(t)
	r.publishTriggers("w", CronTrigger{Name: "a", Schedule: "0 9 * * *"})
	clk.set(t0.Add(9*time.Hour + 20*time.Second))
	r.publishTriggers("w", CronTrigger{Name: "a", Schedule: "0 9 * * *", TZ: "Etc/UTC"})
	r.fire(r.eng, clk.now())
	s := r.triggerState("w", "a")
	if len(s.Runs) != 1 || s.Runs[0].Status != RunStarted || !s.Runs[0].Slot.Equal(t0.Add(9*time.Hour)) {
		t.Fatalf("runs = %+v, want the 09:00 slot started", s.Runs)
	}
	if n := r.count(`SELECT count(*) FROM agents`); n != 1 {
		t.Errorf("%d instances, want 1", n)
	}
}

func TestTriggers_RunsAreKeptNinetyDays(t *testing.T) {
	r, _ := newTriggerRig(t)
	r.publishTriggers("w", CronTrigger{Name: "a", Schedule: "@daily"})
	var id string
	if err := r.pool.QueryRow(context.Background(), `SELECT id::text FROM cron_triggers`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	for i, age := range []time.Duration{91 * 24 * time.Hour, 89 * 24 * time.Hour} {
		if _, err := r.pool.Exec(context.Background(),
			`INSERT INTO trigger_runs (trigger_id, slot, status, created_at) VALUES ($1, $2, 'missed', $3)`,
			id, t0.Add(time.Duration(i)*time.Hour), t0.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := r.eng.purgeTriggerRuns(context.Background()); err != nil || n != 1 {
		t.Fatalf("purged %d, %v; want the 91 day old one only", n, err)
	}
	if n := r.count(`SELECT count(*) FROM trigger_runs`); n != 1 {
		t.Errorf("%d runs left, want 1", n)
	}
}
