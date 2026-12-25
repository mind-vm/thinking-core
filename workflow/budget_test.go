package workflow

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

// priced is a definition whose every call costs `perCall` micros under the
// usageClient below (1000 input tokens, no output).
var pricedJSON = []byte(`{"input_micros_per_mtok": 1000000, "output_micros_per_mtok": 0}`)

// usageClient reports token counts, which the scripted server does not, and
// can hold each call for a while so that overlapping calls are visible.
type usageClient struct {
	llm.Client
	in    int
	delay time.Duration

	mu    sync.Mutex
	spans [][2]time.Time
}

func (u *usageClient) Stream(ctx context.Context, req llm.CompletionRequest, f func(string)) (llm.CompletionResponse, error) {
	start := time.Now()
	time.Sleep(u.delay)
	r, err := u.Client.Stream(ctx, req, f)
	r.InputTokens = u.in
	u.mu.Lock()
	u.spans = append(u.spans, [2]time.Time{start, time.Now()})
	u.mu.Unlock()
	return r, err
}

// newPricedRig is a rig whose model reports uc.in input tokens a call (1000
// when uc is nil).
func newPricedRig(t *testing.T, uc *usageClient, mod func(*Options), replies ...string) *rig {
	t.Helper()
	pool, srv := newRigParts(t, replies...)
	if uc == nil {
		uc = &usageClient{in: 1000}
	}
	e := newEngine(t, pool, srv, func(o *Options) {
		uc.Client = o.LLM
		o.LLM = uc
		if mod != nil {
			mod(o)
		}
	})
	tenant, _, err := e.CreateTenant(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	return &rig{t: t, pool: pool, llm: srv, eng: e, tenant: tenant}
}

func (r *rig) definePriced(id string, packs []string, limits Limits) Definition {
	r.t.Helper()
	d, err := r.eng.PutDefinition(context.Background(), r.tenant.ID,
		Definition{ID: id, Model: "m", Packs: packs, Limits: limits, Pricing: pricedJSON})
	if err != nil {
		r.t.Fatal(err)
	}
	return d
}

func (r *rig) startBudget(def, msg string, budget *int64) Agent {
	r.t.Helper()
	a, err := r.eng.Start(context.Background(), r.tenant.ID, StartSpec{Definition: def, Message: msg, BudgetMicros: budget})
	if err != nil {
		r.t.Fatal(err)
	}
	return a
}

func i64(n int64) *int64 { return &n }

func TestPricingRoundsUp(t *testing.T) {
	p := Pricing{InputMicrosPerMTok: 3_000_000, OutputMicrosPerMTok: 15_000_000}
	for _, c := range []struct {
		in, out int
		want    int64
	}{{0, 0, 0}, {1, 0, 3}, {1000, 0, 3000}, {1000, 1000, 18000}, {0, 1, 15}} {
		if got := p.cost(c.in, c.out); got != c.want {
			t.Errorf("cost(%d, %d) = %d, want %d", c.in, c.out, got, c.want)
		}
	}
	if (Pricing{}).cost(1e6, 1e6) != 0 {
		t.Error("no prices must cost nothing")
	}
}

// A spent budget stops the call before it is made: nothing is stored, not
// even an error step, and the message that would have started the run stays
// in the inbox for whoever resumes.
func TestBudget_ExhaustedPausesWithoutErrorStep(t *testing.T) {
	r := newPricedRig(t, nil, func(o *Options) { o.Workers = 0 })
	r.definePriced("a", nil, Limits{})
	ag := r.startBudget("a", "hello", i64(0))

	out, err := r.eng.runPhase(context.Background(), nil, ag.ID, false)
	if err != nil || out != outFinished {
		t.Fatalf("phase = %v, %v", out, err)
	}
	if st := r.agent(ag.ID); st.Status != StatusPaused || st.WaitingReason != ReasonBudget {
		t.Fatalf("agent = %s/%s, want paused for budget", st.Status, st.WaitingReason)
	}
	if got := r.stepTypes(ag.ID); len(got) != 0 {
		t.Fatalf("steps = %v, want none: no error step for a refusal", got)
	}
	if n := r.count(`SELECT count(*) FROM agent_inbox WHERE consumed_at IS NULL`); n != 1 {
		t.Fatalf("unconsumed inbox rows = %d, want 1", n)
	}
	if n := len(r.llm.Requests()); n != 0 {
		t.Fatalf("%d requests reached the model", n)
	}
}

// A call that finished was paid for even when the phase around it is
// dropped, so the spend must be in the ledger after a fence.
func TestBudget_SpendSurvivesADiscardedPhase(t *testing.T) {
	r := newPricedRig(t, nil, func(o *Options) { o.Workers = 0 }, answerNow)
	r.definePriced("a", nil, Limits{})
	ag := r.start("a", "hello")
	r.eng.hooks.beforeCommit = func(ctx context.Context, id string) {
		if _, err := r.pool.Exec(ctx, `UPDATE agents SET epoch = epoch + 1, version = version + 1 WHERE id = $1`, id); err != nil {
			t.Error(err)
		}
	}
	if out, err := r.eng.runPhase(context.Background(), nil, ag.ID, false); err != nil || out != outFenced {
		t.Fatalf("phase = %v, %v; want fenced", out, err)
	}
	if got := r.agent(ag.ID).BudgetUsedMicros; got != 1000 {
		t.Fatalf("agent spend = %d, want 1000", got)
	}
	if n := r.count(`SELECT used_micros FROM tenant_usage WHERE tenant_id = $1`, r.tenant.ID); n != 1000 {
		t.Fatalf("tenant usage = %d, want 1000", n)
	}
}

func TestBudget_TenantMonthlyBudget(t *testing.T) {
	r := newPricedRig(t, nil, nil, fakellm.Script(`log("working")`), answerNow)
	r.definePriced("a", nil, Limits{})
	if _, err := r.pool.Exec(context.Background(), `UPDATE tenants SET budget_micros_month = 500 WHERE id = $1`, r.tenant.ID); err != nil {
		t.Fatal(err)
	}
	ag := r.start("a", "hello")
	r.run()

	st := r.waitStatus(ag.ID, StatusPaused, wait)
	if st.WaitingReason != ReasonBudget {
		t.Fatalf("paused for %q, want budget", st.WaitingReason)
	}
	// One call went through (the first was under the cap) and its cost
	// crossed it; the second was refused.
	if n := len(r.llm.Requests()); n != 1 {
		t.Fatalf("model requests = %d, want 1", n)
	}
	if got := r.count(`SELECT used_micros FROM tenant_usage WHERE tenant_id = $1 AND period_start = $2`, r.tenant.ID, periodStart(time.Now())); got != 1000 {
		t.Fatalf("tenant usage = %d, want 1000", got)
	}
	// Another tenant is not held back by this one's month.
	other, _, err := r.eng.CreateTenant(context.Background(), "other")
	if err != nil {
		t.Fatal(err)
	}
	if got := r.count(`SELECT count(*) FROM tenant_usage WHERE tenant_id = $1`, other.ID); got != 0 {
		t.Fatalf("another tenant has usage rows: %d", got)
	}
}

// The definition's budget applies to an agent that has none of its own, and
// the agent's own wins.
func TestBudget_DefinitionDefaultAndAgentOverride(t *testing.T) {
	r := newPricedRig(t, nil, func(o *Options) { o.Workers = 0 })
	r.definePriced("a", nil, Limits{BudgetMicros: i64(0)})
	own := r.startBudget("a", "hello", nil)
	rich := r.startBudget("a", "hello", i64(1_000_000))
	ctx := context.Background()
	if _, err := r.pool.Exec(ctx, `DELETE FROM agent_inbox WHERE agent_id = $1`, rich.ID); err != nil {
		t.Fatal(err)
	}
	if out, err := r.eng.runPhase(ctx, nil, own.ID, false); err != nil || out != outFinished {
		t.Fatalf("phase = %v, %v", out, err)
	}
	if st := r.agent(own.ID); st.Status != StatusPaused || st.WaitingReason != ReasonBudget {
		t.Fatalf("definition default not applied: %s/%s", st.Status, st.WaitingReason)
	}
	// rich has no message, so its phase ends the run without a model call;
	// what matters is that it is not paused for budget.
	if out, err := r.eng.runPhase(ctx, nil, rich.ID, false); err != nil || out != outFinished {
		t.Fatalf("phase = %v, %v", out, err)
	}
	if st := r.agent(rich.ID); st.WaitingReason == ReasonBudget {
		t.Fatalf("the agent's own budget did not override the definition's")
	}
}

// S2: an approved agent that runs out of money on its next phase is paused
// without losing what it did, and Resume carries on from there.
func TestBudget_PauseThenResumeAfterApproval(t *testing.T) {
	send, sent := fakellm.CountingPack("send", sandbox.Irreversible)
	r := newPricedRig(t, nil, func(o *Options) { o.Capabilities = map[string]agentloop.Capability{"send": send} },
		fakellm.Script(`send("x"); log("sent")`), answerNow)
	r.definePriced("a", []string{"send"}, Limits{})
	// The first call costs 1000, which meets the budget: it is the last one.
	ag := r.startBudget("a", "mail them", i64(1000))
	r.run()

	r.waitStatus(ag.ID, StatusWaiting, wait)
	as, err := r.eng.Approvals(context.Background(), r.tenant.ID, "pending")
	if err != nil || len(as) != 1 {
		t.Fatalf("approvals = %v, %v", as, err)
	}
	if err := r.eng.Decide(context.Background(), r.tenant.ID, as[0].ID, Decision{Approve: true, Actor: Actor{Name: "t", Admin: true}}); err != nil {
		t.Fatal(err)
	}
	// Approved, the script runs, and the think after it is refused.
	st := r.waitStatus(ag.ID, StatusPaused, wait)
	if st.WaitingReason != ReasonBudget {
		t.Fatalf("paused for %q, want budget", st.WaitingReason)
	}
	if sent.Load() != 1 {
		t.Fatalf("handler ran %d times, want once", sent.Load())
	}

	if _, err := r.pool.Exec(context.Background(), `UPDATE agents SET budget_micros = 100000 WHERE id = $1`, ag.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.eng.Resume(context.Background(), r.tenant.ID, ag.ID, ""); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(ag.ID, StatusCompleted, wait)
	if sent.Load() != 1 {
		t.Fatalf("handler ran %d times after resume, want still once", sent.Load())
	}
	if n := r.count(`SELECT count(*) FROM steps WHERE session_id = $1 AND step_type = 'error'`, ag.ID); n != 0 {
		t.Fatalf("%d error steps", n)
	}
}

// With one slot, two agents of a tenant take turns: no two model calls (one
// per phase here) overlap, and both finish.
func TestLimiter_MaxConcurrentOne(t *testing.T) {
	uc := &usageClient{in: 1000, delay: 300 * time.Millisecond}
	r := newPricedRig(t, uc, nil, answerNow, answerNow)
	r.eng.hooks.snooze = func() time.Duration { return 50 * time.Millisecond }
	r.definePriced("a", nil, Limits{})
	if _, err := r.pool.Exec(context.Background(), `UPDATE tenants SET max_concurrent = 1 WHERE id = $1`, r.tenant.ID); err != nil {
		t.Fatal(err)
	}
	a1, a2 := r.start("a", "one"), r.start("a", "two")
	r.run()
	r.waitStatus(a1.ID, StatusCompleted, wait)
	r.waitStatus(a2.ID, StatusCompleted, wait)

	uc.mu.Lock()
	defer uc.mu.Unlock()
	if len(uc.spans) != 2 {
		t.Fatalf("model calls = %d, want 2", len(uc.spans))
	}
	a, b := uc.spans[0], uc.spans[1]
	if a[0].After(b[0]) {
		a, b = b, a
	}
	if b[0].Before(a[1]) {
		t.Fatalf("phases overlapped: [%v, %v] and [%v, %v]", a[0], a[1], b[0], b[1])
	}
	eventually(t, "leases released", wait, func() bool { return r.count(`SELECT count(*) FROM tenant_leases`) == 0 })
}

// A slot that becomes free is taken at once by a job that was turned away, and
// not only when that job's snooze is over.
func TestLimiter_FreeSlotWakesTheNext(t *testing.T) {
	const agents = 8
	replies := make([]string, agents)
	for i := range replies {
		replies[i] = answerNow
	}
	r := newPricedRig(t, nil, nil, replies...)
	var turned atomic.Int64
	r.eng.hooks.snooze = func() time.Duration { turned.Add(1); return 4900 * time.Millisecond }
	r.definePriced("a", nil, Limits{})
	ctx := context.Background()
	if _, err := r.pool.Exec(ctx, `UPDATE tenants SET max_concurrent = 1 WHERE id = $1`, r.tenant.ID); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for range agents {
		ids = append(ids, r.start("a", "hello").ID)
	}
	start := time.Now()
	r.run()
	for _, id := range ids {
		r.waitStatus(id, StatusCompleted, wait)
	}
	if d := time.Since(start); turned.Load() == 0 || d > 4*time.Second {
		t.Errorf("%d agents took %v, %d were turned away", agents, d, turned.Load())
	}
}

// A slot that becomes free while River has not yet written down that a job was
// turned away finds nobody to wake. Here nobody even tries: the slot belongs to
// a worker that is gone.
func TestLimiter_LooksAgainAfterTurningAway(t *testing.T) {
	r := newPricedRig(t, nil, nil, answerNow)
	ctx := context.Background()
	r.definePriced("a", nil, Limits{})
	if _, err := r.pool.Exec(ctx, `UPDATE tenants SET max_concurrent = 1 WHERE id = $1`, r.tenant.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx,
		`INSERT INTO tenant_leases (tenant_id, agent_id, job_id, expires_at) VALUES ($1, gen_random_uuid(), 0, now() + interval '1 hour')`,
		r.tenant.ID); err != nil {
		t.Fatal(err)
	}
	turned := make(chan struct{}, 10)
	r.eng.hooks.snooze = func() time.Duration {
		if _, err := r.pool.Exec(ctx, `DELETE FROM tenant_leases WHERE job_id = 0`); err != nil {
			t.Error(err)
		}
		turned <- struct{}{}
		return 4900 * time.Millisecond
	}
	ag := r.start("a", "hello")
	r.run()
	<-turned
	start := time.Now()
	r.waitStatus(ag.ID, StatusCompleted, wait)
	if d := time.Since(start); d > 4*time.Second {
		t.Errorf("took %v", d)
	}
}

// Only a job that was turned away is woken: not one of another tenant, not one
// that failed and backs off, not one that sleeps.
func TestLimiter_WakesOnlyTheTurnedAway(t *testing.T) {
	r := newPricedRig(t, nil, func(o *Options) { o.Workers = 0 })
	r.definePriced("a", nil, Limits{})
	ctx := context.Background()
	other, _, err := r.eng.CreateTenant(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.eng.PutDefinition(ctx, other.ID, Definition{ID: "a", Model: "m"}); err != nil {
		t.Fatal(err)
	}
	stranger, err := r.eng.Start(ctx, other.ID, StartSpec{Definition: "a", Message: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	mine, failed, sleeping, turned := r.start("a", "1"), r.start("a", "2"), r.start("a", "3"), r.start("a", "4")
	set := func(id, change string) {
		t.Helper()
		if _, err := r.pool.Exec(ctx, `UPDATE river_job SET scheduled_at = now() + interval '3 seconds'`+change+` WHERE args->>'agent_id' = $1`, id); err != nil {
			t.Fatal(err)
		}
	}
	set(stranger.ID, "")
	set(failed.ID, `, errors = ARRAY['{}'::jsonb]`)
	set(sleeping.ID, `, state = 'scheduled'`)
	set(turned.ID, "")
	due := func() string {
		return r.textOf(`SELECT coalesce(string_agg(args->>'agent_id', ','), '') FROM river_job WHERE kind = 'agent_phase' AND scheduled_at <= now() AND args->>'agent_id' <> '` + mine.ID + `'`)
	}
	for i, want := range []string{turned.ID, turned.ID} {
		if _, _, err := r.eng.wakeNext(ctx, mine.ID); err != nil {
			t.Fatal(err)
		}
		if got := due(); got != want {
			t.Errorf("after %d: due %q, want %q", i+1, got, want)
		}
	}
}

func (r *rig) textOf(q string) string {
	r.t.Helper()
	var s string
	if err := r.pool.QueryRow(context.Background(), q).Scan(&s); err != nil {
		r.t.Fatal(err)
	}
	return s
}

// A job that finds its tenant full never ran: it must not be in the kill
// registry, where a hard kill would look for a phase that is not there.
func TestLimiter_SnoozedJobIsNotRegistered(t *testing.T) {
	r := newPricedRig(t, nil, nil, answerNow)
	r.definePriced("a", nil, Limits{})
	ctx := context.Background()
	if _, err := r.pool.Exec(ctx, `UPDATE tenants SET max_concurrent = 1 WHERE id = $1`, r.tenant.ID); err != nil {
		t.Fatal(err)
	}
	// Somebody else's phase holds the only slot.
	if _, err := r.pool.Exec(ctx,
		`INSERT INTO tenant_leases (tenant_id, agent_id, job_id, expires_at) VALUES ($1, gen_random_uuid(), 0, now() + interval '1 hour')`,
		r.tenant.ID); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	snoozes, registered := 0, 0
	r.eng.hooks.snooze = func() time.Duration {
		r.eng.runs.mu.Lock()
		n := len(r.eng.runs.m)
		r.eng.runs.mu.Unlock()
		mu.Lock()
		snoozes++
		registered += n
		mu.Unlock()
		return 50 * time.Millisecond
	}
	ag := r.start("a", "hello")
	r.run()

	eventually(t, "the job to be snoozed twice", wait, func() bool { mu.Lock(); defer mu.Unlock(); return snoozes >= 2 })
	mu.Lock()
	if registered != 0 {
		t.Fatalf("a snoozed job was registered %d times", registered)
	}
	mu.Unlock()
	if got := r.stepTypes(ag.ID); len(got) != 0 {
		t.Fatalf("a snoozed job ran: %v", got)
	}
	if _, err := r.pool.Exec(ctx, `DELETE FROM tenant_leases WHERE job_id = 0`); err != nil {
		t.Fatal(err)
	}
	r.waitStatus(ag.ID, StatusCompleted, wait)
}

// An expired lease is a worker that died, and does not count.
func TestLimiter_ExpiredLeaseIsIgnored(t *testing.T) {
	r := newPricedRig(t, nil, func(o *Options) { o.Workers = 0 })
	r.definePriced("a", nil, Limits{})
	ctx := context.Background()
	if _, err := r.pool.Exec(ctx, `UPDATE tenants SET max_concurrent = 1 WHERE id = $1`, r.tenant.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx,
		`INSERT INTO tenant_leases (tenant_id, agent_id, job_id, expires_at) VALUES ($1, gen_random_uuid(), 0, now() - interval '1 second')`,
		r.tenant.ID); err != nil {
		t.Fatal(err)
	}
	ag := r.start("a", "hello")
	out, err := r.eng.acquire(ctx, ag.ID, 7)
	if err != nil || out != leaseHeld {
		t.Fatalf("acquire = %v, %v; want held", out, err)
	}
	// The same agent again (a duplicate job) is not turned away by itself.
	if out, err := r.eng.acquire(ctx, ag.ID, 8); err != nil || out != leaseHeld {
		t.Fatalf("second acquire = %v, %v; want held", out, err)
	}
	other := r.start("a", "hello")
	if out, err := r.eng.acquire(ctx, other.ID, 9); err != nil || out != leaseFull {
		t.Fatalf("acquire for another agent = %v, %v; want full", out, err)
	}
	// The first job's release must not free the duplicate's lease.
	r.eng.release(ag.ID, 7)
	if n := r.count(`SELECT count(*) FROM tenant_leases WHERE agent_id = $1`, ag.ID); n != 1 {
		t.Fatalf("release by an old job removed the lease of the new one")
	}
	r.eng.release(ag.ID, 8)
	if n := r.count(`SELECT count(*) FROM tenant_leases`); n != 0 {
		t.Fatalf("leases left: %d", n)
	}
}

// The gate's cap on calls per script is the engine's 50, and a definition can
// lower it, never raise it.
func TestGateCaps_FiftyOneThrowsAndLimitsLower(t *testing.T) {
	count, calls := fakellm.CountingPack("count", sandbox.Read)
	script := fakellm.Script(`let n = 0; try { for (let i = 0; i < 60; i++) { count("x"); n++ } } catch (e) { log("done n=" + n + " " + e.message) }`)
	r := newRig(t, func(o *Options) { o.Capabilities = map[string]agentloop.Capability{"count": count} }, script, answerNow, script, answerNow, script, answerNow)
	r.define("default", []string{"count"}, Limits{})
	r.define("low", []string{"count"}, Limits{MaxCallsPerScript: 5})
	r.define("high", []string{"count"}, Limits{MaxCallsPerScript: 500})
	r.run()

	for _, c := range []struct {
		def  string
		want int64
	}{{"default", 50}, {"low", 5}, {"high", 50}} {
		before := calls.Load()
		ag := r.start(c.def, "go")
		r.waitStatus(ag.ID, StatusCompleted, wait)
		if got := calls.Load() - before; got != c.want {
			t.Errorf("%s: handler ran %d times, want %d", c.def, got, c.want)
		}
		var res string
		for _, s := range r.steps(ag.ID) {
			if s.StepType == "execute_js_result" && res == "" {
				res = s.Content
			}
		}
		if !strings.Contains(res, "done n=") {
			t.Errorf("%s: the script did not see the cap as an error: %q", c.def, res)
		}
	}
}

func TestPutDefinition_RejectsMalformedPricingAndBudget(t *testing.T) {
	r := newPricedRig(t, nil, func(o *Options) { o.Workers = 0 })
	for name, d := range map[string]Definition{
		"not json":      {Pricing: []byte(`nope`)},
		"not an object": {Pricing: []byte(`[1,2]`)},
		"string price":  {Pricing: []byte(`{"input_micros_per_mtok": "3"}`)},
		"typo'd field":  {Pricing: []byte(`{"input_micros_per_mtok": 3, "output_micro_per_mtok": 3}`)},
		"negative":      {Pricing: []byte(`{"input_micros_per_mtok": -3}`)},
		"neg budget":    {Limits: Limits{BudgetMicros: i64(-1)}},
		"no model":      {Model: "-"},
	} {
		d.ID = "bad"
		if d.Model == "-" {
			d.Model = ""
		} else {
			d.Model = "m"
		}
		if _, err := r.eng.PutDefinition(context.Background(), r.tenant.ID, d); !errors.Is(err, ErrInvalidDefinition) {
			t.Errorf("%s: err = %v, want ErrInvalidDefinition", name, err)
		}
	}
	if n := r.count(`SELECT count(*) FROM definitions WHERE id = 'bad'`); n != 0 {
		t.Fatalf("%d bad definitions stored", n)
	}
	for _, ok := range [][]byte{nil, []byte(`{}`), pricedJSON} {
		if _, err := r.eng.PutDefinition(context.Background(), r.tenant.ID, Definition{ID: "ok", Model: "m", Pricing: ok}); err != nil {
			t.Errorf("pricing %q refused: %v", ok, err)
		}
	}
}

// A stored value that cannot be read (written before validation, or by hand)
// refuses the call and pauses the agent, saying why; it does not spend freely.
func TestBudget_UnreadablePricingFailsClosed(t *testing.T) {
	r := newPricedRig(t, nil, func(o *Options) { o.Workers = 0 })
	d := r.definePriced("a", nil, Limits{})
	if _, err := r.pool.Exec(context.Background(),
		`UPDATE definitions SET pricing = '{"input_micros_per_mtok": "x"}' WHERE id = 'a' AND version = $1`, d.Version); err != nil {
		t.Fatal(err)
	}
	ag := r.start("a", "hello")
	if out, err := r.eng.runPhase(context.Background(), nil, ag.ID, false); err != nil || out != outFinished {
		t.Fatalf("phase = %v, %v", out, err)
	}
	if st := r.agent(ag.ID); st.Status != StatusPaused || st.WaitingReason != ReasonPricing {
		t.Fatalf("agent = %s/%q, want paused for %q", st.Status, st.WaitingReason, ReasonPricing)
	}
	if n := len(r.llm.Requests()); n != 0 {
		t.Fatalf("%d requests reached the model", n)
	}
	if got := r.stepTypes(ag.ID); len(got) != 0 {
		t.Fatalf("steps = %v", got)
	}
}
