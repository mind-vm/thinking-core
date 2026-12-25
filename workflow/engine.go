package workflow

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"go.opentelemetry.io/otel/trace"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/redact"
	"github.com/mind-vm/thinking-core/workflow/pgstore"
)

// fetchCooldown is the least time between two looks for new jobs. River's own
// 100 ms suit jobs that take seconds; a phase of a workflow takes about 30 ms,
// and a tenant that may run four at once would wait most of the time. River
// looks this often only while jobs arrive or its workers are full.
const fetchCooldown = 25 * time.Millisecond

// Options configure an Engine. Zero values take the defaults noted.
type Options struct {
	// Pool is the Postgres database the schema of package migrate lives in.
	Pool *pgxpool.Pool

	// LLM is the model client the agents think with. It is wrapped per
	// phase (see llmFor); it is required wherever a worker runs.
	LLM llm.Client

	// Capabilities are the packs a definition may enable by name, laid over
	// the core's defaults (markdown, http, fetch, ai). Anything that reaches
	// the host (files, mail, commands) belongs here and nowhere else, so an
	// engine that was never given one cannot be talked into using it.
	Capabilities map[string]agentloop.Capability

	// Languages are what a workflow may be written in besides JavaScript, by
	// the name a definition gives in Language. Give the same ones to every
	// worker: one that does not know a workflow's language leaves its
	// instances to the others.
	Languages map[string]Language

	// Redactor strips secrets from what the loop stores and emits.
	Redactor *redact.Redactor

	// TracerProvider receives one trace per run: a span per phase, per gated
	// call, per commit and per delivery. Nil means no spans and nothing
	// extra stored.
	TracerProvider trace.TracerProvider

	// MaxPhasesPerJob and PhaseWindow bound how long one job holds a worker:
	// it runs phases back to back until either is reached, then hands the
	// agent to a new job. Defaults 4 and 60s.
	MaxPhasesPerJob int
	PhaseWindow     time.Duration

	// PhaseTimeout caps one phase (Config.RunTimeout). Default 5m.
	PhaseTimeout time.Duration

	// JobTimeout is River's cap on one job. A job starts no phase after
	// PhaseWindow, and a phase that starts inside it runs at most
	// PhaseTimeout, so a job within its limits lasts PhaseWindow +
	// PhaseTimeout (plus a commit); JobTimeout must exceed that or River
	// cancels it. Default 10m.
	JobTimeout time.Duration

	// RescueStuckJobsAfter is how long a job may be marked running before
	// River takes it from a worker it presumes dead and queues it again. It
	// is the time a crashed worker stalls its agent, because the sweep treats
	// a running job as live. River's own default is an hour; this one is
	// JobTimeout plus a minute, the least that cannot rescue a job still
	// inside its limits. It must exceed JobTimeout. River checks for stuck
	// jobs every 30s, on the leader only.
	RescueStuckJobsAfter time.Duration

	// MaxCrashes is how many times a worker may die inside one agent's
	// phases before the agent is failed instead of run again. A phase that
	// exhausts memory kills the process that ran it, and the agent is
	// re-queued as soon as River's rescuer or the sweep notices; without a
	// limit it would take every worker down in turn. Default 3.
	MaxCrashes int

	// WebhookClient delivers webhooks. Nil means a client that refuses to
	// connect to loopback, private, link-local and similar addresses (checked
	// on the address the connection is made to, so a host name cannot talk its
	// way past it) and does not follow redirects; with it, a webhook url must
	// be https. A host that sets its own client owns both rules: it may allow
	// http, and it is trusted to do its own address check.
	WebhookClient *http.Client

	// ApprovalTTL is how long an approval waits for a decision. Default 72h.
	ApprovalTTL time.Duration

	// Workers is how many phase jobs this process runs at once. Zero makes
	// the engine insert-only: it can start agents and answer queries but
	// StartWorker is refused, which is what an API-only process wants.
	Workers int

	// Effects are functions whose real work is delivered after the phase that
	// called them committed, and only if it did (see Effect). Each is
	// enabled for a definition by naming it in Packs, like a capability.
	Effects map[string]Effect

	// EffectTimeout caps one delivery attempt and must be below JobTimeout.
	// Default 30s, or half of JobTimeout if that is shorter.
	EffectTimeout time.Duration

	// EffectWorkers is how many deliveries this process runs at once. Default 4.
	EffectWorkers int

	// EffectBackoff is the wait before the attempt after the nth failed one;
	// a test seam. Default 5s doubling to 10m.
	EffectBackoff func(attempt int) time.Duration

	// Logger receives the engine's and River's logs. Default slog.Default().
	Logger *slog.Logger

	// SimulationTimeout caps the wall time of one simulated run (Simulate).
	// Default 5m. Simulated time is free; this bounds the real time a
	// script's inline sleeps, a slow Validate or a runaway loop can take.
	SimulationTimeout time.Duration

	// SimulationWorkers is how many simulated runs this process runs at once,
	// beside the phase workers and not out of them. Default 2. Only an engine
	// with Workers > 0 works the queue at all.
	SimulationWorkers int

	// MaxActiveSimulations is how many simulations a tenant may have queued
	// or running before POST answers 429. Default 10. The cap is on
	// simulations, not runs: runs per simulation are capped separately.
	MaxActiveSimulations int

	// ShadowRetention is how long a shadow run (and the production data its
	// report holds) is kept before the sweep deletes it. Default 14 days.
	ShadowRetention time.Duration

	// ReplayRetention is how long a replay (whose report holds production
	// data, as a shadow run's does) is kept before the sweep deletes it.
	// Default 14 days.
	ReplayRetention time.Duration

	// Authoring opts the engine into proposals (ADR-0034). Nil leaves a
	// proposal unable to name any pack.
	Authoring *Authoring

	// Now is a clock seam for tests. Default time.Now.
	Now func() time.Time
}

// Engine runs agents: it owns the lifecycle in Postgres and the River worker
// that advances them one phase at a time.
type Engine struct {
	opts   Options
	pool   *pgxpool.Pool
	store  *pgstore.Store
	river  *river.Client[pgx.Tx]
	runs   *runs
	log    *slog.Logger
	tracer trace.Tracer

	// hooks are test seams, set only by this package's tests.
	hooks hooks

	// diagrams caches generated graphs; see DiagramGraph.
	diagrams diagramCache
	// blueprints is the same cache for the Blueprint envelopes.
	blueprints diagramCache

	// warned remembers the irreversible functions already reported as not
	// being an Effect, so the log says it once.
	warned sync.Map

	mu         sync.Mutex
	stopListen context.CancelFunc
	listenDone chan struct{}
	// working ends with the worker; nil while there is none.
	working context.Context
	// looking has the tenants lookAgain is at work for; true asks it to start
	// over.
	looking map[string]bool
	looks   sync.WaitGroup
}

// hooks let a test act between two steps of the worker, where a race
// would otherwise have to be waited for.
type hooks struct {
	// duringProposalCheck runs after a proposal check was read and before it
	// is judged, where a test cancels the job's context.
	duringProposalCheck func(ctx context.Context)
	// beforeCommit runs after a phase was classified and before its commit
	// transaction begins.
	beforeCommit func(ctx context.Context, agentID string)
	// beforeFinish runs when a job has decided it has nothing to do, before
	// it looks at the agent one last time.
	beforeFinish func(ctx context.Context, agentID string)
	// snooze replaces the random wait of a job whose tenant is full.
	snooze func() time.Duration
	// webhookTick replaces the dispatcher's five-second poll.
	webhookTick time.Duration
	// afterParentLock runs inside a phase's commit transaction between the
	// lock on the agent's parent and the lock on the agent. It is where a test
	// makes a writer arrive that wants the child while the commit holds only
	// the parent: with the locks in the other order that writer and this commit
	// wait for each other.
	afterParentLock func(agentID string, to Status)
	// afterBulkLock runs inside a bulk kill after each row it locked.
	afterBulkLock func(agentID string)
	// afterFlush runs inside the commit transaction once the phase's steps
	// and effects are written; an error rolls the commit back.
	afterFlush func() error
	// beforeMigrate runs between a migration's plan and the apply of one
	// instance, which is where an instance moves on in the real world: the
	// fence and the proof inside the apply are what a test of it goes through.
	beforeMigrate func(ctx context.Context, agentID string)
	// beforeSimulate runs in a simulation job just before the run; a panic
	// here is the build failing, which is what the last-attempt path is for.
	beforeSimulate func(simulationID string, run int)
}

// New builds an Engine. It does not start working: call StartWorker.
func New(opts Options) (*Engine, error) {
	if opts.Pool == nil {
		return nil, errors.New("workflow: Options.Pool is required")
	}
	if opts.Workers > 0 && opts.LLM == nil {
		return nil, errors.New("workflow: Options.LLM is required for an engine that works jobs")
	}
	if opts.MaxPhasesPerJob <= 0 {
		opts.MaxPhasesPerJob = 4
	}
	if opts.PhaseWindow <= 0 {
		opts.PhaseWindow = 60 * time.Second
	}
	if opts.PhaseTimeout <= 0 {
		opts.PhaseTimeout = 5 * time.Minute
	}
	if opts.JobTimeout <= 0 {
		opts.JobTimeout = 10 * time.Minute
	}
	if opts.MaxCrashes <= 0 {
		opts.MaxCrashes = 3
	}
	if opts.ApprovalTTL <= 0 {
		opts.ApprovalTTL = 72 * time.Hour
	}
	if opts.RescueStuckJobsAfter == 0 {
		opts.RescueStuckJobsAfter = opts.JobTimeout + time.Minute
	}
	if opts.RescueStuckJobsAfter <= opts.JobTimeout {
		return nil, fmt.Errorf("workflow: RescueStuckJobsAfter (%s) must exceed JobTimeout (%s), or a job still within its limits is rescued and run twice",
			opts.RescueStuckJobsAfter, opts.JobTimeout)
	}
	if opts.JobTimeout <= opts.PhaseWindow+opts.PhaseTimeout {
		return nil, fmt.Errorf("workflow: JobTimeout (%s) must exceed PhaseWindow + PhaseTimeout (%s), or River cancels jobs that are within their limits",
			opts.JobTimeout, opts.PhaseWindow+opts.PhaseTimeout)
	}
	if opts.SimulationTimeout <= 0 {
		// Capped by the job timeout, which a deployment may have shortened;
		// an explicit value is checked below instead.
		opts.SimulationTimeout = min(defaultSimulationTimeout, opts.JobTimeout/2)
	}
	// A run that the job's own limit cuts off would be retried as a crash
	// instead of reported as a run that took too long.
	if opts.SimulationTimeout >= opts.JobTimeout {
		return nil, fmt.Errorf("workflow: SimulationTimeout (%s) must be below JobTimeout (%s), or River cancels a simulation that is within its limit",
			opts.SimulationTimeout, opts.JobTimeout)
	}
	if opts.SimulationWorkers <= 0 {
		opts.SimulationWorkers = 2
	}
	if opts.MaxActiveSimulations <= 0 {
		opts.MaxActiveSimulations = 10
	}
	if opts.ShadowRetention <= 0 {
		opts.ShadowRetention = 14 * 24 * time.Hour
	}
	if opts.ReplayRetention <= 0 {
		opts.ReplayRetention = 14 * 24 * time.Hour
	}
	if opts.EffectTimeout <= 0 {
		// Capped by the job timeout, which a deployment may have shortened
		// for the phases' sake; an explicit value is checked below instead.
		opts.EffectTimeout = min(30*time.Second, opts.JobTimeout/2)
	}
	if opts.EffectWorkers <= 0 {
		opts.EffectWorkers = 4
	}
	if len(opts.Effects) > 0 && opts.EffectTimeout >= opts.JobTimeout {
		return nil, fmt.Errorf("workflow: EffectTimeout (%s) must be below JobTimeout (%s), or River cancels a delivery that is within its limit",
			opts.EffectTimeout, opts.JobTimeout)
	}
	if err := validateEffects(opts.Effects, opts.Capabilities); err != nil {
		return nil, err
	}
	if err := checkAuthoringOptions(&opts); err != nil {
		return nil, err
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}

	e := &Engine{opts: opts, pool: opts.Pool, store: pgstore.New(opts.Pool), runs: newRuns(), log: opts.Logger, tracer: tracerFor(opts.TracerProvider)}

	if opts.Authoring != nil {
		// The engine's own capabilities, laid over a copy of the host's map:
		// the host's is its own, and the two names are refused above, so
		// nothing is replaced.
		caps := make(map[string]agentloop.Capability, len(opts.Capabilities)+2)
		maps.Copy(caps, opts.Capabilities)
		maps.Copy(caps, e.authoringCapabilities())
		e.opts.Capabilities = caps
	}

	workers := river.NewWorkers()
	river.AddWorker(workers, &phaseWorker{e: e})
	river.AddWorker(workers, &ApprovalExpireWorker{e: e})
	river.AddWorker(workers, &WaitDeadlineWorker{e: e})
	river.AddWorker(workers, &sweepWorker{e: e})
	river.AddWorker(workers, &triggerTickWorker{e: e})
	river.AddWorker(workers, &outboxWorker{e: e})
	// Registered on every engine: River refuses to insert a kind it has no
	// worker for, and an insert-only API process must be able to queue runs.
	river.AddWorker(workers, &simulationWorker{e: e})
	river.AddWorker(workers, &proposalCheckWorker{e: e})
	cfg := &river.Config{
		Workers:              workers,
		JobTimeout:           opts.JobTimeout,
		RescueStuckJobsAfter: opts.RescueStuckJobsAfter,
		Logger:               opts.Logger,
		FetchCooldown:        fetchCooldown,
	}
	if opts.Workers > 0 {
		cfg.Queues = map[string]river.QueueConfig{
			QueueAgents:  {MaxWorkers: opts.Workers},
			QueueEffects: {MaxWorkers: opts.EffectWorkers},
			// One at a time: a tick that overlaps itself only contends for
			// the same rows.
			QueueTriggers: {MaxWorkers: 1},
			// Its own queue: model probes will be long, and an agent must
			// never wait behind a test.
			QueueSimulations: {MaxWorkers: opts.SimulationWorkers},
		}
		// Only a client that works jobs has a leader to run the timer, and
		// running on start makes a restarted fleet look at once.
		cfg.PeriodicJobs = []*river.PeriodicJob{
			river.NewPeriodicJob(
				river.PeriodicInterval(sweepInterval),
				func() (river.JobArgs, *river.InsertOpts) { return SweepArgs{}, nil },
				&river.PeriodicJobOpts{RunOnStart: true},
			),
			// Thirty seconds is the latency of a schedule: a slot is started
			// at most that late, which a minute-grained cron can live with.
			river.NewPeriodicJob(
				river.PeriodicInterval(triggerTickEvery),
				func() (river.JobArgs, *river.InsertOpts) { return TriggerTickArgs{}, nil },
				&river.PeriodicJobOpts{RunOnStart: true},
			),
		}
	}
	c, err := river.NewClient(riverpgxv5.New(opts.Pool), cfg)
	if err != nil {
		return nil, fmt.Errorf("workflow: river client: %w", err)
	}
	e.river = c
	return e, nil
}

// StartWorker starts working phase jobs. The kill listener is up before the
// first job can run, so a kill sent after StartWorker returns is heard.
func (e *Engine) StartWorker(ctx context.Context) error {
	if e.opts.Workers <= 0 {
		return errors.New("workflow: Options.Workers is zero: this engine only inserts jobs")
	}
	lctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	ready := make(chan struct{})
	var once sync.Once
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() { defer wg.Done(); e.webhooks().loop(lctx) }()
		listenKills(lctx, e.pool, e.runs, e.log, func() { once.Do(func() { close(ready) }) })
		wg.Wait()
	}()
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		cancel()
		<-done
		return errors.New("workflow: kill listener did not come up")
	case <-ctx.Done():
		cancel()
		<-done
		return ctx.Err()
	}
	e.mu.Lock()
	e.stopListen, e.listenDone = cancel, done
	e.working, e.looking = lctx, map[string]bool{} // before the first job
	e.mu.Unlock()
	if err := e.river.Start(ctx); err != nil {
		cancel()
		<-done
		e.mu.Lock()
		e.stopListen, e.listenDone, e.working = nil, nil, nil
		e.mu.Unlock()
		return fmt.Errorf("workflow: start river: %w", err)
	}
	return nil
}

// Stop stops fetching jobs and waits for the running phases to finish, until
// ctx ends.
func (e *Engine) Stop(ctx context.Context) error { return e.stop(ctx, e.river.Stop) }

// StopAndCancel is Stop for a process that is going away: running phases are
// cancelled, dropped, and their jobs go back to the queue without costing an
// attempt.
func (e *Engine) StopAndCancel(ctx context.Context) error { return e.stop(ctx, e.river.StopAndCancel) }

func (e *Engine) stop(ctx context.Context, stop func(context.Context) error) error {
	err := stop(ctx)
	e.mu.Lock()
	cancel, done := e.stopListen, e.listenDone
	e.stopListen, e.listenDone, e.working = nil, nil, nil
	e.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
		e.looks.Wait()
	}
	return err
}

// CreateTenant makes a tenant and returns its token. The token is shown here
// and never again: only its hash is stored.
func (e *Engine) CreateTenant(ctx context.Context, name string) (Tenant, string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return Tenant{}, "", fmt.Errorf("workflow: token: %w", err)
	}
	token := hex.EncodeToString(raw[:])
	hash := sha256.Sum256([]byte(token))
	t := Tenant{Name: name}
	err := e.pool.QueryRow(ctx,
		`INSERT INTO tenants (name, token_hash) VALUES ($1, $2) RETURNING id::text, created_at`,
		name, hash[:]).Scan(&t.ID, &t.CreatedAt)
	if err != nil {
		return Tenant{}, "", fmt.Errorf("workflow: create tenant: %w", err)
	}
	return t, token, nil
}

// ErrInvalidDefinition wraps what PutDefinition refuses about its input: the
// client's to fix, so the API answers 400 with the reason rather than a 500
// that hides it.
var ErrInvalidDefinition = errors.New("workflow: invalid definition")

// PutDefinition publishes a new version of a definition and returns it with
// the version the engine gave it.
//
// A workflow's code is checked here, with the same two checks that guard it at
// run time, so that a script which could never run is refused with a reason in
// front of its author instead of failing an instance later. Its agents are
// resolved here too: the version each name means is fixed at publish.
func (e *Engine) PutDefinition(ctx context.Context, tenantID string, d Definition) (Definition, error) {
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return Definition{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a committed tx makes this a no-op
	d, err = e.putDefinitionTx(ctx, tx, tenantID, d)
	if err != nil {
		return Definition{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Definition{}, err
	}
	return d, nil
}

// putDefinitionTx is PutDefinition inside the caller's transaction, so that
// publishing a proposal can move the proposal's state in the same commit as
// the version it makes: one place creates versions, and there is no moment
// where a proposal says published and the version is not there, or the other
// way round.
func (e *Engine) putDefinitionTx(ctx context.Context, tx pgx.Tx, tenantID string, d Definition) (Definition, error) {
	if d.Kind == "" {
		d.Kind = KindAgent
	}
	if d.ID == "" {
		return Definition{}, fmt.Errorf("%w: a definition needs an ID", ErrInvalidDefinition)
	}
	var lang Language = javaScript{}
	var err error
	switch d.Kind {
	case KindAgent:
		if d.Model == "" {
			return Definition{}, fmt.Errorf("%w: a definition needs an ID and a Model", ErrInvalidDefinition)
		}
		if d.Code != "" || len(d.Agents) > 0 {
			return Definition{}, fmt.Errorf("%w: definition %s: code and agents belong to a workflow; set kind to %q", ErrInvalidDefinition, d.ID, KindWorkflow)
		}
		if d.Language != "" {
			return Definition{}, fmt.Errorf("%w: definition %s: language belongs to a workflow; set kind to %q", ErrInvalidDefinition, d.ID, KindWorkflow)
		}
		if d.hasOutputSchema() {
			if err := CheckOutputSchema(d.OutputSchema); err != nil {
				return Definition{}, fmt.Errorf("%w: definition %s: %w", ErrInvalidDefinition, d.ID, err)
			}
			// Stored compact, so two spellings of one schema are one text.
			var buf bytes.Buffer
			if err := json.Compact(&buf, d.OutputSchema); err != nil {
				return Definition{}, fmt.Errorf("%w: definition %s: output_schema: %w", ErrInvalidDefinition, d.ID, err)
			}
			d.OutputSchema = buf.Bytes()
		} else {
			d.OutputSchema = nil
		}
	case KindWorkflow:
		if len(d.OutputSchema) > 0 {
			return Definition{}, fmt.Errorf("%w: definition %s: output_schema belongs to an agent; a workflow's output is what its code returns", ErrInvalidDefinition, d.ID)
		}
		if inJavaScript(d) {
			d.Language = "" // one way to say it
		}
		if lang, err = languageOf(&e.opts, d); err == nil {
			err = checkWorkflowIn(lang, d)
		}
		if err != nil {
			return Definition{}, fmt.Errorf("%w: definition %s: %w", ErrInvalidDefinition, d.ID, err)
		}
	default:
		return Definition{}, fmt.Errorf("%w: definition %s: kind must be %q or %q, not %q", ErrInvalidDefinition, d.ID, KindAgent, KindWorkflow, d.Kind)
	}
	if err := checkAuthoringPacks(d); err != nil {
		return Definition{}, fmt.Errorf("%w: definition %s: %w", ErrInvalidDefinition, d.ID, err)
	}
	if err := checkTriggers(&d, lang); err != nil {
		return Definition{}, fmt.Errorf("%w: definition %s: %w", ErrInvalidDefinition, d.ID, err)
	}
	triggers, err := json.Marshal(d.Triggers)
	if err != nil {
		return Definition{}, err
	}
	limits, err := json.Marshal(d.Limits)
	if err != nil {
		return Definition{}, err
	}
	pricing := string(d.Pricing)
	if pricing == "" {
		pricing = "{}"
	}
	// Refused here so that a bad value cannot be stored: the meter can only
	// fail closed on it, which pauses every agent of the definition.
	if _, err := parsePricing(d.Pricing); err != nil {
		return Definition{}, fmt.Errorf("%w: definition %s: %w", ErrInvalidDefinition, d.ID, err)
	}
	if d.Limits.BudgetMicros != nil && *d.Limits.BudgetMicros < 0 {
		return Definition{}, fmt.Errorf("%w: definition %s: limits.budget_micros must not be negative", ErrInvalidDefinition, d.ID)
	}
	switch {
	case d.WatchCount < 0:
		return Definition{}, fmt.Errorf("%w: definition %s: watch_count must not be negative", ErrInvalidDefinition, d.ID)
	case d.WatchCount == 0:
		d.WatchCount = DefaultWatchCount
	}
	pins := map[string]int{}
	if d.Kind == KindWorkflow {
		if pins, err = pinAgents(ctx, tx, tenantID, d.Agents); err != nil {
			return Definition{}, fmt.Errorf("%w: definition %s: %w", ErrInvalidDefinition, d.ID, err)
		}
		d.Agents = pins
		d.CodeHash = CodeHash(d.Code)
	}
	pinning, err := json.Marshal(pins)
	if err != nil {
		return Definition{}, err
	}
	// Read from the text and stored with the version: the code is what the
	// workflow waits for, and a sender is told at the door when its name is not
	// among them.
	d.Signals = []string{}
	if d.Kind == KindWorkflow {
		if d.Signals, err = lang.Signals(d.Code); err != nil {
			return Definition{}, fmt.Errorf("%w: definition %s: %w", ErrInvalidDefinition, d.ID, err)
		}
	}
	// Two publishes of one definition would both read the same max and
	// collide on the key; one of them waiting is cheaper than one failing.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, tenantID+"/"+d.ID); err != nil {
		return Definition{}, err
	}
	err = tx.QueryRow(ctx,
		`INSERT INTO definitions (tenant_id, id, version, model, system_prompt, packs, allow_irreversible, limits, pricing,
		                          kind, description, code, code_hash, agents, watch_count, output_schema, signals, triggers, language)
		 SELECT $1, $2, coalesce(max(version), 0) + 1, $3, $4, $5, $6, $7::json, $8::json, $9, $10, $11, $12, $13::json, $14, $15::json, $16, $17::json, coalesce(nullif($18, ''), 'javascript')
		 FROM definitions WHERE tenant_id = $1 AND id = $2
		 RETURNING version, created_at`,
		tenantID, d.ID, d.Model, d.SystemPrompt, nonNil(d.Packs), nonNil(d.AllowIrreversible), string(limits), pricing,
		d.Kind, d.Description, d.Code, d.CodeHash, string(pinning), d.WatchCount, schemaArg(d.OutputSchema), d.Signals, string(triggers), d.Language).
		Scan(&d.Version, &d.CreatedAt)
	if err != nil {
		return Definition{}, fmt.Errorf("workflow: put definition: %w", err)
	}
	// In the publish's own transaction: a version and the schedule rows that
	// say what it starts are published together or not at all.
	if err := syncCronTriggers(ctx, tx, tenantID, d, e.now()); err != nil {
		return Definition{}, err
	}
	return d, nil
}

// schemaArg is the column value for a schema: NULL, not the text "null", when
// there is none.
func schemaArg(s json.RawMessage) any {
	if len(s) == 0 {
		return nil
	}
	return string(s)
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// The origins an instance can have. cron and child are the engine's own.
const (
	OriginAPI     = "api"
	OriginCron    = "cron"
	OriginWebhook = "webhook"
	OriginChild   = "child"
	OriginMCP     = "mcp"
)

// Start creates an agent from a definition and queues its first phase, all in
// one transaction: an agent without a job would sit running forever, a job
// without an agent would fail.
//
// A workflow instance is started with an Input and an agent with a Message; the
// definition says which, so a wrong one is refused here with the fix.
func (e *Engine) Start(ctx context.Context, tenantID string, spec StartSpec) (Agent, error) {
	switch spec.Origin {
	case "":
		spec.Origin = OriginAPI
		if spec.Foreign {
			spec.Origin = OriginWebhook
		}
	case OriginAPI, OriginMCP:
	case OriginWebhook:
		if !spec.Foreign {
			return Agent{}, invalidf("origin webhook needs Foreign: the input is a third party's")
		}
	case OriginCron, OriginChild:
		return Agent{}, invalidf("origin %q is set by the engine", spec.Origin)
	default:
		return Agent{}, invalidf("unknown origin %q", spec.Origin)
	}
	// The column refuses more than 200; saying so here gives an embedder
	// an error it can act on instead of a failed insert.
	if len(spec.OriginRef) > 200 {
		return Agent{}, invalidf("origin_ref is at most 200 characters, got %d", len(spec.OriginRef))
	}
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return Agent{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a committed tx makes this a no-op

	id, _, err := e.startTx(ctx, tx, tenantID, spec, nil)
	if err != nil {
		return Agent{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Agent{}, err
	}
	return e.Get(ctx, tenantID, id)
}

// childOf says which call of which instance an agent is started for, and the
// id it must have. Nil for an agent a person or a trigger starts.
type childOf struct {
	ParentID string
	Seq      int64
	Index    int
	// ID is derived from the call, so starting the same call twice names the
	// same agent.
	ID string
	// Sources are the parent's untrusted function names (see wfEnv.sources).
	Sources []string
}

// startTx is Start inside a transaction the caller owns: the session, the
// agent row, its first message and its first job. A child is started this way
// from its parent's commit, which is what makes it exist exactly when the
// parent's record of having asked for it does.
//
// created is false when a child's row already existed (a commit that is
// repeated); nothing else is written then, so the child is not told its first
// message twice.
func (e *Engine) startTx(ctx context.Context, tx pgx.Tx, tenantID string, spec StartSpec, parent *childOf) (id string, created bool, err error) {
	// A start path that forgot its origin fails here, loudly, instead of
	// landing as "api" and making the audit record lie.
	if spec.Origin == "" {
		return "", false, fmt.Errorf("workflow: start without an origin")
	}
	def, err := loadDefinition(ctx, tx, tenantID, spec.Definition, spec.Version)
	if err != nil {
		return "", false, err
	}
	watched, err := lockOpenVersion(ctx, tx, tenantID, def)
	if err != nil {
		return "", false, err
	}
	message, state, err := startMessage(def, spec)
	if err != nil {
		return "", false, err
	}
	if err := checkKey(def, spec.Key); err != nil {
		return "", false, err
	}
	if parent != nil {
		id = parent.ID
	} else if spec.fixedID != "" {
		id = spec.fixedID
	} else if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
		return "", false, err
	}
	// The session first: the agent row, the steps and the grants all refer to it.
	if err := e.store.CreateSession(ctx, tx, id, def.Model, def.sessionPrompt()); err != nil {
		return "", false, err
	}
	var parentID *string
	var parentSeq *int64
	var parentIndex *int
	sources := []string{}
	if parent != nil {
		parentID, parentSeq, parentIndex = &parent.ParentID, &parent.Seq, &parent.Index
		if parent.Sources != nil {
			sources = parent.Sources
		}
	}
	// The row keeps what the sender wrote, redacted, because the run's first
	// message no longer does: the taint check reads it from here.
	var foreign *string
	if spec.Foreign {
		// Strict: a document the redactor cannot rewrite without losing
		// something would leave a source that clears addresses it should
		// not, so the start is refused instead.
		red, rerr := redactJSONValues(e.opts.Redactor, spec.Input)
		if rerr != nil {
			return "", false, invalidf("the input cannot be stored redacted: %v", rerr)
		}
		f := string(red)
		foreign = &f
	}
	tag, err := tx.Exec(ctx,
		`INSERT INTO agents (id, tenant_id, definition_id, definition_version, status, budget_micros, parent_id, parent_seq, parent_index, watched, parent_sources, foreign_input, correlation_key, run_version, origin, origin_ref, started_by)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::json, nullif($13, ''), $4, $14, nullif($15, ''), nullif($16, ''))
		 ON CONFLICT DO NOTHING`,
		id, tenantID, def.ID, def.Version, StatusRunning, spec.BudgetMicros, parentID, parentSeq, parentIndex, watched, sources, foreign, spec.Key, spec.Origin, spec.OriginRef, spec.StartedBy)
	if err != nil {
		return "", false, fmt.Errorf("workflow: insert agent: %w", err)
	}
	if tag.RowsAffected() == 0 {
		if parent == nil && spec.Key != "" {
			// A fresh id cannot collide, and the ON CONFLICT above covers every
			// unique index: the one that refused this row is the key's.
			var holder string
			if err := tx.QueryRow(ctx,
				`SELECT id::text FROM agents WHERE tenant_id = $1 AND definition_id = $2 AND correlation_key = $3
				   AND status NOT IN ('completed', 'failed', 'killed')`, tenantID, def.ID, spec.Key).Scan(&holder); errors.Is(err, pgx.ErrNoRows) {
				// The holder ended since: the start can simply be tried again.
				return "", false, fmt.Errorf("%w: the key %q was held by an instance that has just ended; try again", ErrState, spec.Key)
			} else if err != nil {
				return "", false, fmt.Errorf("workflow: find the holder of key %q: %w", spec.Key, err)
			}
			// The holder is the instance this very start names: a repeat of it
			// (or a concurrent one) and not another start taking the key.
			if parent == nil && spec.fixedID != "" && holder == spec.fixedID {
				return id, false, nil
			}
			return "", false, fmt.Errorf("%w: instance %s already has key %q", ErrState, holder, spec.Key)
		}
		return id, false, nil
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO agent_inbox (agent_id, body, initial_state) VALUES ($1, $2, $3::json)`,
		id, message, state); err != nil {
		return "", false, fmt.Errorf("workflow: insert inbox: %w", err)
	}
	if err := statusEvent(ctx, tx, Agent{ID: id, TenantID: tenantID, DefinitionID: def.ID, DefinitionVersion: def.Version, Watched: watched},
		StatusCreated, StatusRunning, map[string]any{"from": StatusCreated, "to": StatusRunning}); err != nil {
		return "", false, err
	}
	// An event, never a step: a step is prompt input. Only the created path
	// writes it, so a repeated start leaves the first record alone.
	started := map[string]any{"origin": spec.Origin, "definition_version": def.Version}
	if spec.OriginRef != "" {
		started["origin_ref"] = spec.OriginRef
	}
	if spec.StartedBy != "" {
		started["started_by"] = spec.StartedBy
	}
	if spec.originSlot != "" {
		started["slot"] = spec.originSlot
	}
	if err := addEvent(ctx, tx, tenantID, id, nil, "started", started); err != nil {
		return "", false, err
	}
	if _, err := e.river.InsertTx(ctx, tx, PhaseArgs{AgentID: id}, nil); err != nil {
		return "", false, fmt.Errorf("workflow: enqueue first phase: %w", err)
	}
	return id, true, nil
}

// Get returns an agent of the tenant. An agent of another tenant is
// ErrNotFound, not a permission error: its existence is not the caller's to know.
func (e *Engine) Get(ctx context.Context, tenantID, agentID string) (Agent, error) {
	ag, err := loadAgent(ctx, e.pool, agentID)
	if err != nil {
		return Agent{}, err
	}
	if ag.TenantID != tenantID {
		return Agent{}, ErrNotFound
	}
	return ag, nil
}
