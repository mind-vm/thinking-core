package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// simAPI is a rig whose engine can simulate: the packs of the simulate tests,
// the invoicing policy, and the definitions the scenario files name, published
// the way a tenant does it.
type simAPI struct {
	*rig
	sim     *simCaps
	deliver atomic.Int64
	actor   Actor
}

func newSimAPI(t *testing.T, mod func(*Options)) *simAPI {
	t.Helper()
	s := &simAPI{sim: newSimCaps(), actor: Actor{Admin: true, Name: "tenant"}}
	s.rig = newRig(t, func(o *Options) {
		o.Capabilities = s.sim.caps
		o.Effects = map[string]Effect{"mailEffect": {
			Class: sandbox.Irreversible, Prompt: "declare function mailEffect(to: string): {id: string, status: string};",
			Targets: firstTo,
			Deliver: func(context.Context, Delivery) error { s.deliver.Add(1); return nil },
		}}
		o.WebhookClient = nil
		withClient(o)
		if mod != nil {
			mod(o)
		}
	})
	if _, err := s.pool.Exec(context.Background(), `UPDATE tenants SET policy = $2::json WHERE id = $1`, s.tenant.ID, invoicePolicy); err != nil {
		t.Fatal(err)
	}
	for _, d := range []Definition{simDef("invoicing", "sendEmail"), simDef("mailer", "mailEffect"), simDef("thinker")} {
		d.Version = 0
		if _, err := s.eng.PutDefinition(context.Background(), s.tenant.ID, d); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func (s *simAPI) start(sc *scenario.Scenario, runs int) SimulationRecord {
	s.t.Helper()
	rec, err := s.eng.StartSimulation(context.Background(), s.tenant.ID, s.actor, SimulationRequest{Scenario: sc, Runs: runs})
	if err != nil {
		s.t.Fatalf("StartSimulation: %v", err)
	}
	return rec
}

func (s *simAPI) await(id string) SimulationRecord {
	s.t.Helper()
	var rec SimulationRecord
	eventually(s.t, "simulation "+id+" to be done", 30*time.Second, func() bool {
		var err error
		if rec, err = s.eng.Simulation(context.Background(), s.tenant.ID, id); err != nil {
			s.t.Fatal(err)
		}
		return rec.Status == SimDone
	})
	return rec
}

// zeroWall drops the one field that is real time, so two reports of the same
// scenario can be compared byte for byte.
func zeroWall(t *testing.T, rep *scenario.Report) string {
	t.Helper()
	cp := *rep
	cp.Runs = append([]scenario.Result(nil), rep.Runs...)
	for i := range cp.Runs {
		cp.Runs[i].Duration.WallMs = 0
	}
	b, err := json.Marshal(&cp)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The API's answer is the offline simulator's answer: a job that ran a
// different loop, policy or clock would make a scenario pass in CI and fail
// here, or the other way round.
func TestSimulation_ResultEqualsOfflineSimulate(t *testing.T) {
	s := newSimAPI(t, nil)
	s.run()
	for _, file := range []string{"invoice.yaml", "effect.yaml", "approval_unanswered.yaml"} {
		sc := loadSim(t, file)
		agent := sc.Agent
		rec := s.start(sc, 2)
		if rec.Status != SimQueued && rec.Status != SimRunning {
			t.Fatalf("%s: a new simulation is %s, want queued", file, rec.Status)
		}
		got := s.await(rec.ID)

		def, err := loadDefinition(context.Background(), s.pool, s.tenant.ID, agent, 0)
		if err != nil {
			t.Fatal(err)
		}
		want, err := Simulate(context.Background(), s.eng.opts, SimulationInput{
			Scenario: loadSim(t, file), Definition: def, Policy: json.RawMessage(invoicePolicy), Runs: 2})
		if err != nil {
			t.Fatal(err)
		}
		if g, w := zeroWall(t, got.Result), zeroWall(t, want); g != w {
			t.Errorf("%s: the job's report differs from Simulate's\njob:     %s\noffline: %s", file, g, w)
		}
		if got.Passed == nil || *got.Passed != want.Summary.Passed {
			t.Errorf("%s: passed = %v, want %d", file, got.Passed, want.Summary.Passed)
		}
	}
	if n := s.sim.reals(); n != 0 {
		t.Fatalf("%d real handlers ran during simulations", n)
	}
}

// What makes a simulation safe to offer to an assistant: it leaves nothing the
// engine acts on. Every table an agent's life writes stays empty, and the
// receiver of a subscribed webhook hears nothing.
func TestSimulation_LeavesNoTraceInTheAgentsTables(t *testing.T) {
	s := newSimAPI(t, nil)
	rc := newReceiver(t)
	s.subscribe(rc.srv.URL)
	s.eng.hooks.webhookTick = 20 * time.Millisecond
	s.run()

	// Scenarios that open an approval, send mail, stage an effect and ask a
	// question: every path that would write somewhere else.
	// A workflow simulation too: stages, a Read, an Effect and a continuation
	// are the writes a workflow would make to the instance's own rows, and an
	// agent() is a row of the agents table in production: a stubbed child and
	// one that runs its loop must leave none.
	for _, file := range []string{"invoice.yaml", "effect.yaml", "approval_unanswered.yaml", "ask_unanswered.yaml", "sleep.yaml",
		"workflow_stages.yaml", "workflow_continue.yaml", "workflow_agent_stub.yaml", "workflow_agent_nested.yaml"} {
		rec := s.start(loadSim(t, file), 1)
		s.await(rec.ID)
	}
	time.Sleep(300 * time.Millisecond) // long enough for several webhook ticks

	for _, table := range []string{"agents", "agent_inbox", "sessions", "steps", "grants", "pack_calls", "approvals", "inputs", "outbox", "events", "webhook_deliveries", "tenant_usage", "tenant_leases"} {
		if n := s.count(`SELECT count(*) FROM ` + table); n != 0 {
			t.Errorf("table %s has %d rows after simulations, want 0", table, n)
		}
	}
	if n := s.count(`SELECT count(*) FROM river_job WHERE kind IN ('agent_phase', 'approval_expire', 'outbox_effect')`); n != 0 {
		t.Errorf("%d agent, approval or effect jobs exist", n)
	}
	if got := rc.requests(); len(got) != 0 {
		t.Errorf("the webhook receiver was sent %d requests", len(got))
	}
	if n := s.deliver.Load(); n != 0 {
		t.Errorf("an effect was delivered %d times", n)
	}
	if n := s.sim.reals(); n != 0 {
		t.Errorf("%d real handlers ran", n)
	}
	if n := s.count(`SELECT count(*) FROM simulation_runs`); n != 9 {
		t.Errorf("simulation_runs has %d rows, want 9", n)
	}
}

// A definition published, or a policy changed, after the POST must not change
// what the simulation says: the run is of what the caller submitted.
func TestSimulation_SnapshotsDefinitionAndPolicy(t *testing.T) {
	// An insert-only engine queues the simulation; a second engine on the
	// same database runs it after the world has moved.
	s := newSimAPI(t, func(o *Options) { o.Workers, o.LLM = 0, nil })
	rec := s.start(loadSim(t, "invoice.yaml"), 1)
	if rec.Definition.ID != "invoicing" || rec.Definition.Version != 1 {
		t.Fatalf("definition = %+v, want invoicing v1", rec.Definition)
	}

	ctx := context.Background()
	// v2 has no packs at all: a simulation of it could not do what the scenario does.
	if _, err := s.eng.PutDefinition(ctx, s.tenant.ID, Definition{ID: "invoicing", Model: "m"}); err != nil {
		t.Fatal(err)
	}
	// Without the finance rule only an approver could approve createInvoice.
	if _, err := s.pool.Exec(ctx, `UPDATE tenants SET policy = '{}'::json WHERE id = $1`, s.tenant.ID); err != nil {
		t.Fatal(err)
	}

	worker := newEngine(t, s.pool, s.llm, func(o *Options) {
		o.Capabilities, o.Effects = s.eng.opts.Capabilities, s.eng.opts.Effects
	})
	runWorker(t, worker)
	got := s.await(rec.ID)
	if got.Passed == nil || *got.Passed != 1 {
		t.Fatalf("passed = %v: the run saw the definition or policy as they are now, not as submitted: %+v", got.Passed, got.Result.Runs[0].Expect)
	}
	if v := got.Result.Definition.Version; v != 1 {
		t.Fatalf("the report says definition v%d, want v1", v)
	}
	if roles := got.Result.Runs[0].Approvals[0].Roles; len(roles) != 1 || roles[0] != "finance" {
		t.Fatalf("approval roles = %v, want the policy as it was at POST", roles)
	}
}

func TestSimulation_DraftAndVersionedAgent(t *testing.T) {
	s := newSimAPI(t, nil)
	s.run()
	ctx := context.Background()
	// A second version, so id@version has something to choose between.
	if _, err := s.eng.PutDefinition(ctx, s.tenant.ID, Definition{ID: "thinker", Model: "m", SystemPrompt: "v2"}); err != nil {
		t.Fatal(err)
	}

	sc := loadSim(t, "ai_answered.yaml")
	sc.Agent = "thinker@1"
	rec := s.start(sc, 1)
	got := s.await(rec.ID)
	if got.Definition.ID != "thinker" || got.Definition.Version != 1 || got.Definition.Draft {
		t.Fatalf("definition = %+v, want thinker v1", got.Definition)
	}
	if got.Passed == nil || *got.Passed != 1 {
		t.Fatalf("thinker@1 did not pass: %+v", got.Result.Runs[0])
	}

	// Inline in the scenario.
	sc = loadSim(t, "ai_answered.yaml")
	sc.Agent = ""
	sc.Definition = json.RawMessage(`{"id":"wip","model":"m","packs":["ai"]}`)
	got = s.await(s.start(sc, 1).ID)
	if !got.Definition.Draft || got.Definition.ID != "wip" || got.Definition.Version != 0 {
		t.Fatalf("definition = %+v, want draft wip", got.Definition)
	}
	if got.Passed == nil || *got.Passed != 1 {
		t.Fatalf("the draft did not pass: %+v", got.Result.Runs[0])
	}

	// A draft in the request replaces what the scenario names.
	rec, err := s.eng.StartSimulation(ctx, s.tenant.ID, s.actor, SimulationRequest{
		Scenario: loadSim(t, "ai_answered.yaml"), Definition: &Definition{Model: "m", Packs: []string{"ai"}}})
	if err != nil {
		t.Fatal(err)
	}
	got = s.await(rec.ID)
	if !got.Definition.Draft || got.Definition.ID != "draft" {
		t.Fatalf("definition = %+v, want the request's draft", got.Definition)
	}

	// Nothing the tenant has published, nothing inline: a 400, not a failed job.
	for _, bad := range []string{"nobody", "thinker@9", "thinker@x"} {
		sc = loadSim(t, "ai_answered.yaml")
		sc.Agent = bad
		if _, err := s.eng.StartSimulation(ctx, s.tenant.ID, s.actor, SimulationRequest{Scenario: sc}); !errors.Is(err, ErrInvalid) {
			t.Errorf("agent %q: err = %v, want ErrInvalid", bad, err)
		}
	}
	sc = loadSim(t, "ai_answered.yaml")
	sc.Agent, sc.Definition = "", json.RawMessage(`{"model":"m","typo":1}`)
	if _, err := s.eng.StartSimulation(ctx, s.tenant.ID, s.actor, SimulationRequest{Scenario: sc}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a draft with an unknown field: err = %v, want ErrInvalid", err)
	}
}

func TestSimulation_AnotherTenantDoesNotSeeIt(t *testing.T) {
	s := newSimAPI(t, nil)
	s.run()
	rec := s.start(loadSim(t, "ai_answered.yaml"), 1)
	other, _, err := s.eng.CreateTenant(context.Background(), "other")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.eng.Simulation(context.Background(), other.ID, rec.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another tenant's read = %v, want ErrNotFound", err)
	}
	if list, err := s.eng.Simulations(context.Background(), other.ID, 10); err != nil || len(list) != 0 {
		t.Fatalf("another tenant lists %d simulations (%v)", len(list), err)
	}
	// The other tenant cannot name this tenant's definition either.
	if _, err := s.eng.StartSimulation(context.Background(), other.ID, s.actor, SimulationRequest{Scenario: loadSim(t, "ai_answered.yaml")}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a tenant simulated another's definition: %v", err)
	}
	if _, err := s.eng.Simulation(context.Background(), s.tenant.ID, "not-a-uuid"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a malformed id = %v, want ErrNotFound", err)
	}
}

func TestSimulation_QuotaAndRunsCap(t *testing.T) {
	// Insert-only: nothing finishes, so the active count only grows.
	s := newSimAPI(t, func(o *Options) { o.Workers, o.LLM, o.MaxActiveSimulations = 0, nil, 10 })
	for i := 0; i < 10; i++ {
		s.start(loadSim(t, "ai_answered.yaml"), 1)
	}
	_, err := s.eng.StartSimulation(context.Background(), s.tenant.ID, s.actor, SimulationRequest{Scenario: loadSim(t, "ai_answered.yaml")})
	if !errors.Is(err, ErrQuota) {
		t.Fatalf("the 11th active simulation: err = %v, want ErrQuota", err)
	}
	if n := s.count(`SELECT count(*) FROM simulations`); n != 10 {
		t.Fatalf("%d simulations stored, want 10: a refused one left a row", n)
	}

	// Another tenant has its own quota.
	other, _, _ := s.eng.CreateTenant(context.Background(), "other")
	if _, err := s.eng.PutDefinition(context.Background(), other.ID, simDef("thinker")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.eng.StartSimulation(context.Background(), other.ID, s.actor, SimulationRequest{Scenario: loadSim(t, "ai_answered.yaml")}); err != nil {
		t.Fatalf("another tenant was refused: %v", err)
	}

	for _, runs := range []int{MaxSimulationRuns + 1, -1} {
		_, err := s.eng.StartSimulation(context.Background(), s.tenant.ID, s.actor, SimulationRequest{Scenario: loadSim(t, "ai_answered.yaml"), Runs: runs})
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("runs %d: err = %v, want ErrInvalid", runs, err)
		}
	}
}

// Three runs are three jobs, and the simulation is finished by exactly one of
// them: one transition to done, one notification.
func TestSimulation_RunsFinalizeOnce(t *testing.T) {
	s := newSimAPI(t, nil)
	ctx := context.Background()
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `LISTEN `+simulationChannel); err != nil {
		t.Fatal(err)
	}

	rec := s.start(loadSim(t, "ai_answered.yaml"), 3)
	if n := s.count(`SELECT count(*) FROM river_job WHERE kind = 'simulation_run' AND args->>'simulation_id' = $1`, rec.ID); n != 3 {
		t.Fatalf("%d jobs queued, want 3", n)
	}
	s.run()
	got := s.await(rec.ID)

	if n := s.count(`SELECT count(*) FROM simulation_runs WHERE simulation_id = $1`, rec.ID); n != 3 {
		t.Fatalf("%d run rows, want 3", n)
	}
	if got.Passed == nil || *got.Passed != 3 || got.FinishedRuns != 3 || len(got.Result.Runs) != 3 {
		t.Fatalf("passed %v, finished %d, runs %d; want 3 of each", got.Passed, got.FinishedRuns, len(got.Result.Runs))
	}
	notes := 0
	for {
		wctx, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
		n, err := conn.Conn().WaitForNotification(wctx)
		cancel()
		if err != nil {
			break
		}
		if n.Channel == simulationChannel && n.Payload == rec.ID {
			notes++
		}
	}
	if notes != 1 {
		t.Fatalf("%d notifications, want exactly 1", notes)
	}
}

// A job that runs again (rescued, or inserted twice) adds nothing: the run's
// primary key and the row lock make finishing idempotent.
func TestSimulation_AJobThatRunsAgainChangesNothing(t *testing.T) {
	s := newSimAPI(t, nil)
	ctx := context.Background()
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `LISTEN `+simulationChannel); err != nil {
		t.Fatal(err)
	}
	s.run()
	rec := s.start(loadSim(t, "ai_answered.yaml"), 1)
	first := s.await(rec.ID)

	var calls atomic.Int64
	s.eng.hooks.beforeSimulate = func(string, int) { calls.Add(1) }
	if _, err := s.eng.river.Insert(ctx, SimulationRunArgs{SimulationID: rec.ID, Run: 1}, nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the repeated job to complete", 20*time.Second, func() bool {
		return s.count(`SELECT count(*) FROM river_job WHERE kind = 'simulation_run' AND state NOT IN ('completed')`) == 0
	})
	second := s.await(rec.ID)
	if calls.Load() != 0 {
		t.Fatalf("a run that already had its row was simulated again (%d times)", calls.Load())
	}
	if n := s.count(`SELECT count(*) FROM simulation_runs WHERE simulation_id = $1`, rec.ID); n != 1 {
		t.Fatalf("%d run rows after a repeated job, want 1", n)
	}
	if !first.FinishedAt.Equal(*second.FinishedAt) {
		t.Fatalf("finished_at moved from %s to %s: the simulation was finished twice", first.FinishedAt, second.FinishedAt)
	}
	notes := 0
	for {
		wctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		_, err := conn.Conn().WaitForNotification(wctx)
		cancel()
		if err != nil {
			break
		}
		notes++
	}
	if notes != 1 {
		t.Fatalf("%d notifications, want 1", notes)
	}
}

// The unit under the idempotence: storing the same run twice is one row.
func TestSimulation_DuplicateRunInsertIsANoOp(t *testing.T) {
	s := newSimAPI(t, func(o *Options) { o.Workers, o.LLM = 0, nil })
	rec := s.start(loadSim(t, "ai_answered.yaml"), 2)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO simulation_runs (simulation_id, run, passed, report) VALUES ($1, 1, true, '{}'::json) ON CONFLICT DO NOTHING`, rec.ID); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := s.count(`SELECT count(*) FROM simulation_runs WHERE simulation_id = $1`, rec.ID); n != 1 {
		t.Fatalf("%d rows, want 1", n)
	}
	var st string
	if err := s.pool.QueryRow(ctx, `SELECT status FROM simulations WHERE id = $1`, rec.ID).Scan(&st); err != nil || st != SimQueued {
		t.Fatalf("status = %q (%v): one of two runs must not finish the simulation", st, err)
	}
}

// A run that cannot even be built, on its last attempt, is a run with status
// error, and the simulation still finishes: it must not sit queued forever.
func TestSimulation_LastAttemptWritesAnErrorRun(t *testing.T) {
	s := newSimAPI(t, nil)
	var attempts atomic.Int64
	s.eng.hooks.beforeSimulate = func(string, int) {
		attempts.Add(1)
		panic("the build blew up")
	}
	s.run()
	got := s.await(s.start(loadSim(t, "ai_answered.yaml"), 1).ID)
	if n := attempts.Load(); n != simulationMaxAttempts {
		t.Fatalf("%d attempts, want %d", n, simulationMaxAttempts)
	}
	if got.Passed == nil || *got.Passed != 0 {
		t.Fatalf("passed = %v, want 0", got.Passed)
	}
	run := got.Result.Runs[0]
	if run.Status != scenario.StatusError || run.Failure == "" {
		t.Fatalf("run = %q (%q), want an error run that says why", run.Status, run.Failure)
	}
	if got.Failure == "" {
		t.Fatal("the simulation does not carry the failure")
	}
}

// A run that fails once and then works is retried, not recorded as an error.
func TestSimulation_ATransientFailureIsRetried(t *testing.T) {
	s := newSimAPI(t, nil)
	var attempts atomic.Int64
	s.eng.hooks.beforeSimulate = func(string, int) {
		if attempts.Add(1) == 1 {
			panic("once")
		}
	}
	s.run()
	got := s.await(s.start(loadSim(t, "ai_answered.yaml"), 1).ID)
	if got.Passed == nil || *got.Passed != 1 || got.Result.Runs[0].Status != scenario.StatusCompleted {
		t.Fatalf("the retried run did not pass: %+v", got.Result.Runs[0])
	}
}

// An API process has no workers and no model: it must still take the POST and
// leave the jobs for a process that has.
func TestSimulation_InsertOnlyEngineQueuesTheJobs(t *testing.T) {
	s := newSimAPI(t, func(o *Options) { o.Workers, o.LLM = 0, nil })
	rec := s.start(loadSim(t, "ai_answered.yaml"), 3)
	time.Sleep(300 * time.Millisecond)
	got, err := s.eng.Simulation(context.Background(), s.tenant.ID, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != SimQueued || got.Result != nil || got.FinishedRuns != 0 {
		t.Fatalf("status %s, finished %d: an engine without workers ran something", got.Status, got.FinishedRuns)
	}
	if n := s.count(`SELECT count(*) FROM river_job WHERE kind = 'simulation_run' AND queue = $1 AND state = 'available'`, QueueSimulations); n != 3 {
		t.Fatalf("%d available jobs on %s, want 3", n, QueueSimulations)
	}
}

func TestSimulation_OptionsValidation(t *testing.T) {
	pool, srv := newRigParts(t)
	client := newEngine(t, pool, srv, nil).opts.LLM
	_, err := New(Options{Pool: pool, LLM: client, Workers: 1, SimulationTimeout: 20 * time.Minute})
	if err == nil {
		t.Fatal("a SimulationTimeout above JobTimeout was accepted")
	}
	// A short JobTimeout lowers the default instead of refusing it.
	e, err := New(Options{Pool: pool, LLM: client, Workers: 1, JobTimeout: 90 * time.Second, PhaseTimeout: 20 * time.Second, PhaseWindow: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if e.opts.SimulationTimeout != 45*time.Second {
		t.Fatalf("default SimulationTimeout = %s, want half the job timeout", e.opts.SimulationTimeout)
	}
}

// A workflow snapshot is {workflow, agents}, and the report is of the
// workflow as submitted, with its stages and output.
func TestSimulation_WorkflowSnapshotAndReport(t *testing.T) {
	s := newSimAPI(t, nil)
	s.run()
	rec := s.start(loadSim(t, "workflow_stages.yaml"), 1)
	rec = s.await(rec.ID)
	if rec.Status != SimDone || rec.Passed == nil || *rec.Passed != 1 || !rec.Definition.Draft || rec.Definition.ID != "order-flow" {
		t.Fatalf("record = %+v", rec)
	}
	run := rec.Result.Runs[0]
	if !reflect.DeepEqual(run.Stages, []string{"lookup", "notify"}) || len(run.Output) == 0 {
		t.Errorf("run = %+v", run)
	}
	var raw string
	if err := s.pool.QueryRow(context.Background(), `SELECT definition::text FROM simulations WHERE id = $1`, rec.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var snap struct {
		Workflow map[string]any
		Agents   map[string]any
	}
	if err := json.Unmarshal([]byte(raw), &snap); err != nil || snap.Workflow["kind"] != "workflow" || snap.Agents == nil || len(snap.Agents) != 0 {
		t.Errorf("snapshot = %s (%v)", raw, err)
	}

	// A stored workflow, by name, with a draft replacing it by request.
	if _, err := s.eng.PutDefinition(context.Background(), s.tenant.ID, Definition{ID: "stored", Kind: KindWorkflow, Code: `stage("s"); return 1;`}); err != nil {
		t.Fatal(err)
	}
	sc := &scenario.Scenario{Name: "stored", Workflow: "stored", Input: json.RawMessage(`null`),
		Expect: &scenario.Expect{Stages: []string{"s"}, Output: json.RawMessage(`1`)}}
	if rec = s.await(s.start(sc, 1).ID); rec.Passed == nil || *rec.Passed != 1 || rec.Definition.ID != "stored" || rec.Definition.Version != 1 {
		t.Errorf("stored workflow: %+v", rec)
	}
	draft := Definition{Kind: KindWorkflow, Code: `stage("d"); return 2;`}
	sc.Expect = &scenario.Expect{Stages: []string{"d"}, Output: json.RawMessage(`2`)}
	rec, err := s.eng.StartSimulation(context.Background(), s.tenant.ID, s.actor, SimulationRequest{Scenario: sc, Definition: &draft})
	if err != nil {
		t.Fatal(err)
	}
	if rec = s.await(rec.ID); rec.Passed == nil || *rec.Passed != 1 || !rec.Definition.Draft {
		t.Errorf("draft workflow: %+v", rec)
	}

	// Code that publishing would refuse is refused before it is queued.
	bad := Definition{Kind: KindWorkflow, Code: `if (input) { return 1; }`}
	if _, err := s.eng.StartSimulation(context.Background(), s.tenant.ID, s.actor, SimulationRequest{Scenario: sc, Definition: &bad}); !errors.Is(err, ErrInvalid) {
		t.Errorf("bad code: %v", err)
	}
}

// A workflow's snapshot holds the agents it calls at the versions it pins, and
// the run is of those, not of whatever is published when the job runs.
func TestSimulation_WorkflowSnapshotsItsAgents(t *testing.T) {
	s := newSimAPI(t, func(o *Options) { o.Workers, o.LLM = 0, nil })
	rec := s.start(loadSim(t, "workflow_agent_nested.yaml"), 1)

	// v2 of the agent has no packs: run now, its child could not look anything up.
	if _, err := s.eng.PutDefinition(context.Background(), s.tenant.ID, Definition{ID: "thinker", Model: "m"}); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := s.pool.QueryRow(context.Background(), `SELECT definition::text FROM simulations WHERE id = $1`, rec.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var snap struct {
		Agents map[string]struct {
			ID      string
			Version int
			Packs   []string
		}
	}
	if err := json.Unmarshal([]byte(raw), &snap); err != nil || snap.Agents["thinker"].Version != 1 || len(snap.Agents["thinker"].Packs) == 0 {
		t.Fatalf("snapshot = %s (%v)", raw, err)
	}

	worker := newEngine(t, s.pool, s.llm, func(o *Options) {
		o.Capabilities, o.Effects = s.eng.opts.Capabilities, s.eng.opts.Effects
	})
	runWorker(t, worker)
	got := s.await(rec.ID)
	if got.Passed == nil || *got.Passed != 1 {
		t.Fatalf("passed = %v: the run saw the agent as published now: %+v", got.Passed, got.Result.Runs[0].Expect)
	}

	// A scenario naming an agent the workflow does not declare is refused when
	// queued, not turned into a gap.
	sc := loadSim(t, "workflow_agent_nested.yaml")
	sc.Agents = map[string]scenario.AgentAnswer{"thinkr": {Answer: scenario.Answer{Returns: json.RawMessage(`"x"`)}}}
	if _, err := s.eng.StartSimulation(context.Background(), s.tenant.ID, s.actor, SimulationRequest{Scenario: sc}); !errors.Is(err, ErrInvalid) {
		t.Errorf("misspelt agent: %v", err)
	}
	// And so is a workflow that declares an agent the tenant does not have.
	sc = loadSim(t, "workflow_agent_stub.yaml")
	draft := Definition{Kind: KindWorkflow, Code: `return agent("ghost", "x");`, Agents: map[string]int{"ghost": 0}}
	if _, err := s.eng.StartSimulation(context.Background(), s.tenant.ID, s.actor, SimulationRequest{Scenario: sc, Definition: &draft}); !errors.Is(err, ErrInvalid) {
		t.Errorf("undeclared tenant agent: %v", err)
	}
}
