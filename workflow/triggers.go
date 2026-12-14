package workflow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	// The zone database travels with the binary: a schedule in Europe/Berlin
	// must mean the same thing in a scratch container as on a laptop.
	_ "time/tzdata"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/robfig/cron/v3"

	"github.com/mind-vm/thinking-core/workflow/scriptcheck"
)

// Limits on what a definition may declare. Each trigger is a row the tick
// reads every thirty seconds, so the cap is what keeps one publish from
// making the tick expensive for everyone.
const (
	maxCronTriggers   = 10
	maxTriggerInput   = 64 << 10
	triggerTickEvery  = 30 * time.Second
	maxFiresPerTick   = 100
	triggerRunsShown  = 20
	maxSlotsCounted   = 10000
	minEveryInterval  = time.Minute
	missedSkipGrace   = 2 * time.Minute
	triggerNameMaxLen = 64
	maxWebhookSignals = 50
	defaultTriggerTZ  = "UTC"
	OverlapSkip       = "skip"
	OverlapAllow      = "allow"
	MissedOnce        = "once"
	MissedSkip        = "skip"
	RunStarted        = "started"
	RunSkippedOverlap = "skipped_overlap"
	RunRefused        = "refused"
	RunMissed         = "missed"
)

// Triggers say what starts a workflow without a person: a schedule, or a
// third party's webhook. They are part of a published version.
type Triggers struct {
	Cron    []CronTrigger   `json:"cron,omitempty"`
	Webhook *WebhookTrigger `json:"webhook,omitempty"`
}

func (t Triggers) empty() bool { return len(t.Cron) == 0 && t.Webhook == nil }

// CronTrigger starts one instance of its definition at every slot of its
// schedule. The input is what the publisher wrote, so it is trusted like any
// input a person starts an instance with: this is an ordinary start, not a
// foreign one.
type CronTrigger struct {
	Name string `json:"name"`
	// Schedule is five fields (minute hour day-of-month month day-of-week) or
	// a descriptor (@daily, @hourly, @every 5m). CRON_TZ= is refused: the zone
	// is TZ, so there is one place to read it.
	Schedule string `json:"schedule"`
	// TZ is an IANA zone name; empty is UTC.
	TZ    string          `json:"tz,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
	// Overlap is "skip" (the default: no new instance while the last one of
	// this trigger has not ended) or "allow".
	Overlap string `json:"overlap,omitempty"`
	// Missed is what to do about slots that passed while nothing was ticking:
	// "once" (the default) starts one instance for all of them, "skip" starts
	// none and records that they were missed.
	Missed string `json:"missed,omitempty"`
}

// WebhookTrigger says a third party may start the workflow, send it signals,
// or both, through the inbound endpoint.
type WebhookTrigger struct {
	Start   bool     `json:"start,omitempty"`
	Signals []string `json:"signals,omitempty"`
}

var (
	triggerNameRe = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

	// Seconds are not a field: a schedule finer than the tick could not be
	// kept, and the refusal beats a promise the engine would break.
	cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)
)

// normalize fills the defaults, so what is stored says what it means.
func (c *CronTrigger) normalize() {
	if c.TZ == "" {
		c.TZ = defaultTriggerTZ
	}
	if c.Overlap == "" {
		c.Overlap = OverlapSkip
	}
	if c.Missed == "" {
		c.Missed = MissedOnce
	}
	if len(bytes.TrimSpace(c.Input)) == 0 {
		c.Input = json.RawMessage("null")
	}
}

// starBit is robfig's mark on a field written as `*` or `*/n`. It is
// unexported there; TestSlots_StarBit pins the value against the library.
const starBit = 1 << 63

// slots is a parsed schedule that knows how to read it in a zone.
//
// A schedule with a fixed hour ("30 2 * * *") means a wall-clock time, as in
// Vixie cron: the clock reads 02:30 once a day, so it starts once a day. Plain
// instants would start it twice on the autumn changeover and never on the
// spring one. A schedule over every hour ("0 * * * *", "*/15 * * * *") and
// "@every" count instants: an hourly job keeps firing through the repeated
// hour and the gap.
type slots struct {
	sched cron.Schedule
	loc   *time.Location
	// wall is set when the hour field is fixed.
	wall *cron.SpecSchedule
}

// next is the first slot strictly after prev, in UTC; zero if there is none.
func (s *slots) next(prev time.Time) time.Time {
	if s.wall == nil {
		n := s.sched.Next(prev.In(s.loc))
		if n.IsZero() {
			return n
		}
		return n.UTC()
	}
	// The schedule is read on the wall-clock calendar, as UTC values so that
	// robfig sees no changeover at all. Starting a few hours early finds a
	// slot that the gap moved later than prev (02:30 shown at 03:30); the
	// instants that are not after prev are rejected below and the walk goes on.
	l := prev.In(s.loc)
	w := time.Date(l.Year(), l.Month(), l.Day(), l.Hour(), l.Minute(), l.Second(), 0, time.UTC).Add(-3 * time.Hour)
	for range 64 {
		n := s.wall.Next(w)
		if n.IsZero() {
			return n
		}
		if at := wallToInstant(n, s.loc); at.After(prev) {
			return at
		}
		w = n
	}
	return time.Time{}
}

// wallToInstant is the instant a wall-clock reading (given as UTC fields) is
// in loc, with the changeovers decided here and not left to time.Date: a time
// that happens twice is its first occurrence, and a time that does not exist
// is read with the offset from before the gap, which shows it later by the
// length of the gap (02:30 becomes 03:30 in Berlin).
func wallToInstant(w time.Time, loc *time.Location) time.Time {
	_, before := w.Add(-24 * time.Hour).In(loc).Zone()
	_, after := w.Add(24 * time.Hour).In(loc).Zone()
	var found []time.Time
	for _, off := range []int{before, after} {
		at := w.Add(-time.Duration(off) * time.Second)
		l := at.In(loc)
		if l.Year() == w.Year() && l.Month() == w.Month() && l.Day() == w.Day() && l.Hour() == w.Hour() && l.Minute() == w.Minute() {
			found = append(found, at)
		}
	}
	switch len(found) {
	case 0:
		return w.Add(-time.Duration(before) * time.Second).UTC()
	case 2:
		if found[1].Before(found[0]) {
			return found[1].UTC()
		}
	}
	return found[0].UTC()
}

// latest is the last slot at or before now and the one after it, found by
// walking from a start that is moved further back until the walk fits under
// the cap. It is for a gap so long that counting the slots one by one is not
// worth it.
func (s *slots) latest(now time.Time) (slot, next time.Time, ok bool) {
	for k := time.Hour; k < 1000*24*time.Hour; k *= 2 {
		slot = s.next(now.Add(-k))
		if slot.IsZero() || slot.After(now) {
			continue
		}
		next = s.next(slot)
		steps := 0
		for !next.IsZero() && !next.After(now) && steps < maxSlotsCounted {
			slot, next = next, s.next(next)
			steps++
		}
		if steps < maxSlotsCounted {
			return slot, next, true
		}
	}
	return time.Time{}, time.Time{}, false
}

// everyHour reads the hour field of a five-field schedule: robfig drops its
// star mark for "*/2", but "every second hour" is still a count of instants,
// not a wall-clock time.
func everyHour(spec string) bool {
	f := strings.Fields(spec)
	return len(f) == 5 && (strings.HasPrefix(f[1], "*") || strings.HasPrefix(f[1], "?"))
}

// parse returns the schedule of a trigger that has been normalized.
func (c CronTrigger) parse() (*slots, error) {
	spec := strings.TrimSpace(c.Schedule)
	if spec == "" {
		return nil, errors.New("schedule is empty")
	}
	if strings.HasPrefix(spec, "CRON_TZ=") || strings.HasPrefix(spec, "TZ=") {
		return nil, errors.New(`the schedule must not carry CRON_TZ= or TZ=: give the zone in "tz"`)
	}
	tz := c.TZ
	if tz == "" {
		tz = defaultTriggerTZ
	}
	// "Local" would make a schedule mean whatever the server's zone is.
	if tz == "Local" {
		return nil, errors.New(`tz "Local" depends on the server; name an IANA zone such as "Europe/Berlin"`)
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("tz %q is not an IANA zone name", tz)
	}
	sched, err := cronParser.Parse(spec)
	if err != nil {
		return nil, fmt.Errorf("schedule %q: %v", spec, err)
	}
	if every, ok := sched.(cron.ConstantDelaySchedule); ok && every.Delay < minEveryInterval {
		return nil, fmt.Errorf("schedule %q fires every %s; the tick runs every %s, so the shortest interval is %s", spec, every.Delay, triggerTickEvery, minEveryInterval)
	}
	out := &slots{sched: sched, loc: loc}
	if sp, ok := sched.(*cron.SpecSchedule); ok && sp.Hour&starBit == 0 && !everyHour(spec) {
		out.wall = sp
	}
	if out.next(time.Now()).IsZero() {
		return nil, fmt.Errorf("schedule %q never fires (a day that no month has?)", spec)
	}
	return out, nil
}

// NextFires lists the next n times the trigger fires after from, in UTC. It is
// what an author reads to see that a schedule means what they meant.
func NextFires(c CronTrigger, from time.Time, n int) ([]time.Time, error) {
	c.normalize()
	sched, err := c.parse()
	if err != nil {
		return nil, err
	}
	out := make([]time.Time, 0, n)
	t := from
	for len(out) < n {
		t = sched.next(t)
		if t.IsZero() {
			break
		}
		out = append(out, t)
	}
	return out, nil
}

// checkTriggers is everything about a definition's triggers that can be
// decided without the database. It normalizes the cron triggers in place.
func checkTriggers(d *Definition) error {
	t := &d.Triggers
	if t.empty() {
		return nil
	}
	if d.Kind != KindWorkflow {
		return errors.New("triggers belong to a workflow: an agent is started with a message, and a schedule or a webhook has none")
	}
	if len(t.Cron) > maxCronTriggers {
		return fmt.Errorf("triggers: %d cron triggers, over the %d a definition may have", len(t.Cron), maxCronTriggers)
	}
	seen := map[string]bool{}
	for i := range t.Cron {
		c := &t.Cron[i]
		if len(c.Name) > triggerNameMaxLen || !triggerNameRe.MatchString(c.Name) {
			return fmt.Errorf("triggers: cron trigger name %q must be lowercase letters, digits, - and _, starting with a letter, at most %d long", c.Name, triggerNameMaxLen)
		}
		if seen[c.Name] {
			return fmt.Errorf("triggers: cron trigger %q is declared twice", c.Name)
		}
		seen[c.Name] = true
		c.normalize()
		if c.Overlap != OverlapSkip && c.Overlap != OverlapAllow {
			return fmt.Errorf("triggers: %s: overlap must be %q or %q", c.Name, OverlapSkip, OverlapAllow)
		}
		if c.Missed != MissedOnce && c.Missed != MissedSkip {
			return fmt.Errorf("triggers: %s: missed must be %q or %q", c.Name, MissedOnce, MissedSkip)
		}
		if len(c.Input) > maxTriggerInput {
			return fmt.Errorf("triggers: %s: the input is %d bytes, over the %d a trigger may carry", c.Name, len(c.Input), maxTriggerInput)
		}
		canon, err := canonicalJSON(c.Input)
		if err != nil {
			return fmt.Errorf("triggers: %s: the input must be JSON: %v", c.Name, err)
		}
		c.Input = canon
		if _, err := c.parse(); err != nil {
			return fmt.Errorf("triggers: %s: %v", c.Name, err)
		}
	}
	if w := t.Webhook; w != nil {
		if !w.Start && len(w.Signals) == 0 {
			return errors.New("triggers: webhook allows neither a start nor any signal; remove it or say what it may do")
		}
		if len(w.Signals) > maxWebhookSignals {
			return fmt.Errorf("triggers: webhook lists %d signals, over the %d allowed", len(w.Signals), maxWebhookSignals)
		}
		names := map[string]bool{}
		for _, s := range w.Signals {
			if !signalNameRe.MatchString(s) {
				return fmt.Errorf("triggers: webhook signal %q is not a name", s)
			}
			if names[s] {
				return fmt.Errorf("triggers: webhook signal %q is listed twice", s)
			}
			names[s] = true
		}
	}
	if w := t.Webhook; w != nil && len(w.Signals) > 0 {
		// The names the code waits for are read here, from the same text
		// PutDefinition stores them from: a webhook allowed to send a signal
		// that nothing waits for would be buffered and never taken.
		declared, err := scriptcheck.Signals(d.Code)
		if err != nil {
			return err
		}
		for _, s := range w.Signals {
			if !slices.Contains(declared, s) {
				list := "none"
				if len(declared) > 0 {
					list = strings.Join(declared, ", ")
				}
				return fmt.Errorf("triggers: webhook signal %q is not one the code waits for with signal(); declared: %s", s, list)
			}
		}
	}
	return nil
}

// syncCronTriggers makes the rows match the version just published. A trigger
// whose schedule and zone did not change keeps its next slot: republishing
// must not skip a slot that was coming, nor fire one again. source_version
// always moves to the new version, which is also what re-arms a trigger whose
// old version was killed.
func syncCronTriggers(ctx context.Context, tx pgx.Tx, tenantID string, d Definition, now time.Time) error {
	// Never nil: a nil slice is NULL to Postgres and ALL(NULL) deletes nothing.
	names := make([]string, 0, len(d.Triggers.Cron))
	for _, c := range d.Triggers.Cron {
		names = append(names, c.Name)
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM cron_triggers WHERE tenant_id = $1 AND definition_id = $2 AND name <> ALL($3::text[])`,
		tenantID, d.ID, names); err != nil {
		return fmt.Errorf("workflow: drop triggers: %w", err)
	}
	for _, c := range d.Triggers.Cron {
		sched, err := c.parse()
		if err != nil {
			return err
		}
		next := sched.next(now)
		if next.IsZero() {
			return fmt.Errorf("%w: definition %s: trigger %s never fires", ErrInvalidDefinition, d.ID, c.Name)
		}
		// next_fire_at is only replaced when the schedule or zone differ, and
		// then not if the old one is already due: that slot has not been
		// ticked yet, and replacing it would lose it. trigger_runs' key keeps
		// it from being started twice.
		if _, err := tx.Exec(ctx,
			`INSERT INTO cron_triggers (tenant_id, definition_id, name, schedule, tz, input, overlap, missed, source_version, next_fire_at)
			 VALUES ($1, $2, $3, $4, $5, $6::json, $7, $8, $9, $10)
			 ON CONFLICT (tenant_id, definition_id, name) DO UPDATE SET
			   input = EXCLUDED.input, overlap = EXCLUDED.overlap, missed = EXCLUDED.missed,
			   source_version = EXCLUDED.source_version,
			   next_fire_at = CASE WHEN (cron_triggers.schedule = EXCLUDED.schedule AND cron_triggers.tz = EXCLUDED.tz)
			                         OR cron_triggers.next_fire_at <= $11
			                       THEN cron_triggers.next_fire_at ELSE EXCLUDED.next_fire_at END,
			   schedule = EXCLUDED.schedule, tz = EXCLUDED.tz`,
			tenantID, d.ID, c.Name, strings.TrimSpace(c.Schedule), c.TZ, string(c.Input), c.Overlap, c.Missed, d.Version, next, now); err != nil {
			return fmt.Errorf("workflow: save trigger %s: %w", c.Name, err)
		}
	}
	return nil
}

// triggerRunsKept is how long a decided slot stays readable. Ninety days is a
// quarter of history for "why did it not run" and bounds a minutely trigger to
// about 130k rows; without it the table grows for as long as the trigger lives.
const triggerRunsKept = 90 * 24 * time.Hour

// purgeTriggerRuns drops decided slots older than triggerRunsKept.
func (e *Engine) purgeTriggerRuns(ctx context.Context) (int64, error) {
	tag, err := e.pool.Exec(ctx, `DELETE FROM trigger_runs WHERE created_at < $1`, e.now().Add(-triggerRunsKept))
	return tag.RowsAffected(), err
}

// TriggerTickArgs is the periodic job that fires what is due. It is leader-local
// like the sweep, which is safe because a slot is acted on once whoever runs it.
type TriggerTickArgs struct{}

func (TriggerTickArgs) Kind() string { return "trigger_tick" }

func (TriggerTickArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: QueueTriggers, MaxAttempts: 3}
}

// QueueTriggers is the River queue trigger_tick runs in. Its own queue, not a
// higher priority: River's priorities run 1 to 4 and phase jobs already take
// the highest (1, the default), so the only way to outrank them would be to
// move every phase down. A queue of its own never waits behind a phase backlog,
// and with missed=skip a slot that is on time is not recorded as missed because
// the tick sat in line.
const QueueTriggers = "triggers"

type triggerTickWorker struct {
	river.WorkerDefaults[TriggerTickArgs]
	e *Engine
}

func (w *triggerTickWorker) Work(ctx context.Context, _ *river.Job[TriggerTickArgs]) error {
	n, err := w.e.fireDueTriggers(ctx, w.e.now())
	if n > 0 {
		w.e.log.Info("workflow: triggers fired", "slots", n)
	}
	return err
}

type dueTrigger struct {
	id            string
	tenantID      string
	definitionID  string
	name          string
	schedule      string
	tz            string
	input         json.RawMessage
	overlap       string
	missed        string
	sourceVersion int
	nextFireAt    time.Time
	lastInstance  *string
}

// fireDueTriggers decides every slot that is due at now and reports how many
// triggers it acted on, at most maxFiresPerTick: the rest wait for the next
// tick, so a backlog cannot hold the worker for long.
//
// One transaction per trigger, so one that fails (a definition that cannot
// start) leaves the others alone. The row lock with SKIP LOCKED means two
// engines ticking at once split the work; trigger_runs' key and the instance
// id derived from the slot are what remain true if the lock were ever not
// enough.
func (e *Engine) fireDueTriggers(ctx context.Context, now time.Time) (int, error) {
	acted := 0
	// Never nil: a nil slice is NULL to Postgres, and <> ALL(NULL) matches nothing.
	failed := []string{}
	var firstErr error
	for acted < maxFiresPerTick {
		var did bool
		var id string
		err := e.withTx(ctx, func(tx pgx.Tx) error {
			did, id = false, ""
			rows, err := tx.Query(ctx,
				`SELECT id::text, tenant_id::text, definition_id, name, schedule, tz, input::text, overlap, missed, source_version, next_fire_at, last_instance_id::text
				 FROM cron_triggers WHERE next_fire_at <= $1 AND id::text <> ALL($2::text[])
				 ORDER BY next_fire_at, id LIMIT 1 FOR UPDATE SKIP LOCKED`, now, failed)
			if err != nil {
				return err
			}
			defer rows.Close()
			if !rows.Next() {
				return rows.Err()
			}
			var t dueTrigger
			var input string
			if err := rows.Scan(&t.id, &t.tenantID, &t.definitionID, &t.name, &t.schedule, &t.tz, &input, &t.overlap, &t.missed, &t.sourceVersion, &t.nextFireAt, &t.lastInstance); err != nil {
				return err
			}
			rows.Close()
			t.input = json.RawMessage(input)
			id, did = t.id, true
			return e.fireTrigger(ctx, tx, t, now)
		})
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			e.log.Error("workflow: trigger failed", "trigger", id, "error", err)
			if id == "" {
				break
			}
			failed = append(failed, id)
			continue
		}
		if !did {
			break
		}
		acted++
	}
	return acted, firstErr
}

// fireTrigger acts on the slots of one locked, due trigger.
func (e *Engine) fireTrigger(ctx context.Context, tx pgx.Tx, t dueTrigger, now time.Time) error {
	c := CronTrigger{Name: t.name, Schedule: t.schedule, TZ: t.tz}
	sched, err := c.parse()
	if err != nil {
		// Stored rows were checked at publish; this is a zone database that
		// lost a name. Failing loudly is better than guessing a slot.
		return fmt.Errorf("trigger %s of %s: %w", t.name, t.definitionID, err)
	}
	// Every slot from the stored one up to now. Only the last one starts
	// anything; the others are what "missed" counts.
	slot, count := t.nextFireAt, 1
	next := sched.next(slot)
	for !next.IsZero() && !next.After(now) && count < maxSlotsCounted {
		slot, count = next, count+1
		next = sched.next(slot)
	}
	if !next.IsZero() && !next.After(now) {
		// Past the cap the walk is no longer the latest slot, and starting
		// that one and then the current one would be two starts for one gap.
		// Look for the latest slot from nearer to now; the count is then
		// only known to be at least the cap.
		var ok bool
		if slot, next, ok = sched.latest(now); !ok {
			return fmt.Errorf("trigger %s of %s: no slot found near %s", t.name, t.definitionID, now)
		}
		count = maxSlotsCounted + 1
	}
	if next.IsZero() {
		return fmt.Errorf("trigger %s of %s has no slot after %s", t.name, t.definitionID, slot)
	}
	missed := count - 1

	status, reason := RunStarted, ""
	switch {
	case t.missed == MissedSkip && now.Sub(slot) > missedSkipGrace:
		// Not even the latest slot is on time: nothing is started, and the
		// record says how many passed.
		status, missed = RunMissed, count
		reason = fmt.Sprintf("%d slot(s) passed while nothing was ticking; missed is skip", count)
	}
	instance := uuid.NewSHA1(uuid.MustParse(t.id), []byte(slot.UTC().Format(time.RFC3339Nano))).String()

	if status == RunStarted && t.overlap == OverlapSkip && t.lastInstance != nil {
		var st string
		err := tx.QueryRow(ctx, `SELECT status FROM agents WHERE id = $1`, *t.lastInstance).Scan(&st)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && Status(st) != StatusCompleted && Status(st) != StatusFailed && Status(st) != StatusKilled {
			status, reason = RunSkippedOverlap, "the previous instance "+*t.lastInstance+" is still "+st+"; overlap is skip"
		}
	}

	tag, err := tx.Exec(ctx,
		`INSERT INTO trigger_runs (trigger_id, slot, status, reason, instance_id, missed) VALUES ($1, $2, $3, $4, $5, $6)
		 ON CONFLICT (trigger_id, slot) DO NOTHING`,
		t.id, slot, status, reason, runInstance(status, instance, t.lastInstance), missed)
	if err != nil {
		return fmt.Errorf("workflow: record trigger run: %w", err)
	}
	started := false
	if tag.RowsAffected() == 1 && status == RunStarted {
		var refusal string
		started, refusal, err = e.startFromTrigger(ctx, tx, t, instance, slot)
		if err != nil {
			return err
		}
		if !started {
			if _, err := tx.Exec(ctx,
				`UPDATE trigger_runs SET status = $3, reason = $4, instance_id = NULL WHERE trigger_id = $1 AND slot = $2`,
				t.id, slot, RunRefused, refusal); err != nil {
				return err
			}
		}
	}
	var last any = t.lastInstance
	if started {
		last = instance
	}
	if _, err := tx.Exec(ctx,
		`UPDATE cron_triggers SET next_fire_at = $2, last_instance_id = $3 WHERE id = $1`,
		t.id, next.UTC(), last); err != nil {
		return fmt.Errorf("workflow: advance trigger: %w", err)
	}
	return nil
}

func runInstance(status, instance string, last *string) any {
	switch status {
	case RunStarted:
		return instance
	case RunSkippedOverlap:
		return last
	}
	return nil
}

// startFromTrigger is an ordinary start of the version the trigger was
// published with, under a savepoint so that a refusal (a killed version, a
// definition that is gone) is recorded instead of rolling the slot back and
// being retried every tick for ever. Anything else is the database's and is
// returned.
func (e *Engine) startFromTrigger(ctx context.Context, tx pgx.Tx, t dueTrigger, instance string, slot time.Time) (started bool, refusal string, err error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return false, "", err
	}
	spec := StartSpec{Definition: t.definitionID, Version: t.sourceVersion, Input: t.input, fixedID: instance,
		Origin: OriginCron, OriginRef: t.id, originSlot: slot.UTC().Format(time.RFC3339)}
	_, _, serr := e.startTx(ctx, sp, t.tenantID, spec, nil)
	if serr == nil {
		return true, "", sp.Commit(ctx)
	}
	_ = sp.Rollback(ctx)
	if errors.Is(serr, ErrState) || errors.Is(serr, ErrNotFound) || errors.Is(serr, ErrInvalid) {
		return false, fmt.Sprintf("%v; publish a new version to re-arm the trigger", serr), nil
	}
	return false, "", serr
}

// TriggerRun is one decided slot of a cron trigger.
type TriggerRun struct {
	Slot       time.Time `json:"slot"`
	Status     string    `json:"status"`
	Reason     string    `json:"reason,omitempty"`
	InstanceID string    `json:"instance_id,omitempty"`
	Missed     int       `json:"missed,omitempty"`
}

// TriggerState is a cron trigger as it stands, with what it did lately.
type TriggerState struct {
	Name           string          `json:"name"`
	Schedule       string          `json:"schedule"`
	TZ             string          `json:"tz"`
	Input          json.RawMessage `json:"input"`
	Overlap        string          `json:"overlap"`
	Missed         string          `json:"missed"`
	SourceVersion  int             `json:"source_version"`
	NextFireAt     time.Time       `json:"next_fire_at"`
	LastInstanceID string          `json:"last_instance_id,omitempty"`
	Runs           []TriggerRun    `json:"runs"`
}

// Triggers reads a definition's cron triggers with their last runs.
func (e *Engine) Triggers(ctx context.Context, tenantID, definitionID string) ([]TriggerState, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return nil, err
	}
	var exists bool
	if err := e.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM definitions WHERE tenant_id = $1 AND id = $2)`, tenantID, definitionID).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%w: definition %q", ErrNotFound, definitionID)
	}
	rows, err := e.pool.Query(ctx,
		`SELECT id::text, name, schedule, tz, input::text, overlap, missed, source_version, next_fire_at, coalesce(last_instance_id::text, '')
		 FROM cron_triggers WHERE tenant_id = $1 AND definition_id = $2 ORDER BY name`, tenantID, definitionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TriggerState{}
	var ids []string
	for rows.Next() {
		var s TriggerState
		var id, input string
		if err := rows.Scan(&id, &s.Name, &s.Schedule, &s.TZ, &input, &s.Overlap, &s.Missed, &s.SourceVersion, &s.NextFireAt, &s.LastInstanceID); err != nil {
			return nil, err
		}
		s.Input, s.Runs = json.RawMessage(input), []TriggerRun{}
		out, ids = append(out, s), append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for i, id := range ids {
		rr, err := e.pool.Query(ctx,
			`SELECT slot, status, reason, coalesce(instance_id::text, ''), missed FROM trigger_runs
			 WHERE trigger_id = $1 ORDER BY slot DESC LIMIT $2`, id, triggerRunsShown)
		if err != nil {
			return nil, err
		}
		for rr.Next() {
			var r TriggerRun
			if err := rr.Scan(&r.Slot, &r.Status, &r.Reason, &r.InstanceID, &r.Missed); err != nil {
				rr.Close()
				return nil, err
			}
			out[i].Runs = append(out[i].Runs, r)
		}
		if err := rr.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}
