# ADR-0026: Simulations are jobs over in-memory runs, isolated from agents

- **Status:** Exploring
- **Confidence:** Medium — isolation and idempotent finishing are tested against Postgres and mutation-checked, driven end to end with the built binary; never run under real load or by a real assistant yet
- **Decided:** 2026-12-12
- **Last reviewed:** 2026-12-12
- **Consumers:** the workflow engine's API (`POST /v1/simulations`), and any
  assistant or CI job that writes a scenario and wants to see an agent run
  before the agent exists for real.

## Context

[ADR-0025](0025-simulation-is-a-gate-seam-that-fails-closed.md) makes a run
with nothing real behind it possible, and `workflow.Simulate` drives one in
process with no database. Over HTTP the question is where it runs and what it
may leave behind.

The API process is insert-only: it has no model client and starts no workers
(`Workers == 0`), so it is cheap to scale and cannot be talked into spending.
A simulation is CPU and memory the API process was not sized for, and the next
phase adds model probes that run for minutes, N times over. And a simulation
must never be mistaken for an agent: if it wrote agent rows, steps, approvals
or events, a tenant's approvers would be asked about a test, its webhooks
would fire, and an effect could be delivered.

## Decision

- **One River job per run, on a queue of its own.** `simulation_run` jobs run
  on `simulations` with their own worker count (`SimulationWorkers`, default
  2), registered only where `Workers > 0`. A burst of simulations cannot take
  a phase slot, and the API process only inserts. River gives retry and rescue
  for free; three attempts, with a short linear backoff, because a retry here
  repeats work in memory and someone is waiting for the answer.
- **The job runs `simulateRun` over memory and writes two tables.**
  `simulations` and `simulation_runs` are all it touches. No `agents`,
  `steps`, `approvals`, `outbox`, `events` or `webhook_deliveries` row exists
  afterwards, which a test asserts table by table, with a subscribed webhook
  receiver that must hear nothing.
- **Everything the run depends on is snapshotted at POST.** The scenario
  (normalised to JSON), the definition (inline draft, or the stored version
  `id@version` resolved at that moment) and `tenants.policy` are copied into
  the row. A definition published or a policy changed afterwards does not
  change what the simulation says, and a retry on another process runs what
  was submitted. A scenario cannot carry a policy: what the tenant allows is
  the tenant's to say, or a passing scenario would prove nothing about
  production.
- **Finishing is idempotent.** The run row is keyed by `(simulation_id, run)`.
  A job stores its run, completes itself and, if it was the last, marks the
  simulation done and notifies, in one transaction that first locks the
  simulation row. Two jobs finishing together serialise on the lock, so
  exactly one sees the full count; a rescued or duplicated job inserts
  nothing (`ON CONFLICT DO NOTHING`) and finishes nothing twice.
- **The last attempt writes an error run.** A run that cannot be carried out
  (a build that panics, a stored document that does not parse) is retried; on
  the last attempt the job stores a run with `status: "error"` and the reason,
  and the simulation finishes. The alternative, failing the job, would leave a
  simulation queued forever. A cancelled job (shutdown) is never stored as an
  error: it goes back to the queue.
- **A quota, not a budget, in 2.1.** A tenant may have `MaxActiveSimulations`
  (default 10) queued or running; the next POST is 429. The count and the
  insert share an advisory lock so two POSTs cannot both take the last slot.
  Runs per simulation are capped at 20, because a scripted model repeats
  itself and more runs only test determinism. Simulations get their own cost
  ledger (`simulations.cost_micros`, zero until model probes), never the
  agents' budget: an assistant iterating on scenarios must not pause
  production, and production spend must not block tests.
- **Who may simulate.** The tenant's token, or a principal holding the role
  `simulator`. It is a smaller power than the token (it reads definitions and
  policy and uses worker time, and changes nothing), so an assistant that
  writes scenarios should hold only it. Another tenant's id is a 404, like an
  agent's.
- **`GET /v1/simulations/{id}?wait=`** polls the row every 250 ms, at most 60 s,
  and answers the current state when time is up. The row is the one source of
  truth, so the wait works whichever process holds the connection; the NOTIFY
  on `workflow_simulations` is for hosts that want to listen instead.

## Consequences

**Buys.** A simulation cannot wake an approver, fire a webhook, deliver an
effect or spend an agent's budget, because it has no path to the tables that
do. The API process stays insert-only. The result over HTTP is the result of
`workflow.Simulate`, which a test asserts byte for byte (but wall time).

**Costs.** A simulation needs a worker process: a deployment with only
`--role server` accepts POSTs and leaves them queued, and says so only through
the status. Snapshots make a simulation large (the scenario, the definition and
the policy are stored per request) and old rows are not pruned yet. A
simulation runs on the memory of a worker that is also running agents.

## What would change our mind

- Simulations that outnumber agents on a worker host: then they want separate
  worker processes (`--role` gains a simulation-only value) rather than a queue
  on the same ones.
- Model probes whose cost matters: the ledger and a per-request cap move from
  schema to enforcement, and the 20-run cap rises.
- Rows piling up: retention becomes a periodic job beside the sweep.

## Cost of change

Medium. The two tables and the queue name are in migration 0010 and in River's
job rows; the wire shape of the record and the report is public and additive
only.

## Revisions

- 2026-12-12 — Written with the API and jobs change (S5), after
  [ADR-0025](0025-simulation-is-a-gate-seam-that-fails-closed.md) and
  `workflow.Simulate`.

- 2026-12-14 — A third kind, `replay`, joins `scenario` and `shadow`
  ([ADR-0033](0033-a-replay-answers-a-new-version-from-an-ended-instances-record-and-reports-where-it-leaves-it.md)).
  The `kind` check is widened and the existing reads already filter their own
  kind, which is what keeps a replay out of the simulator's sight.
