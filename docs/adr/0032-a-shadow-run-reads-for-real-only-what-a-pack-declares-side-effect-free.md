# ADR-0032: A shadow run reads for real only what a pack declares side-effect free

- **Status:** Working
- **Confidence:** Medium — built and reviewed (every rule has a test that fails when the rule is removed); the declarations of the built-in packs and the budget have not met a real tenant yet
- **Decided:** 2026-12-14
- **Last reviewed:** 2026-12-14
- **Consumers:** `sandbox.FuncSpec.Shadow`, `sandbox.Simulation.Shadow`,
  `sandbox.DeclareShadow`, the workflow engine's shadow runs
  (`POST /v1/shadow-runs`, `workflow shadow`), the `shadow` role
  ([ADR-0025](0025-simulation-is-a-gate-seam-that-fails-closed.md),
  [ADR-0026](0026-simulations-are-jobs-over-in-memory-runs.md)).

## Context

A simulation answers every call itself, so it cannot say what a new version
would have done with last week's invoices: the invoices are the fake's. A shadow
run feeds a draft the inputs of real instances and lets it read real systems,
with everything else still simulated. The product owner wants it in production
(decided 2026-12-14).

The seam almost exists and is too loose. `Simulation.Real` can already free a
`Read`, with no word from the function's author; the workflow avoids it only
because its own predicate refuses `Read`. A host predicate is a statement about
a deployment, not about a function, and "Read" only means the function does not
change *our* state. A read receipt, a seen mark, an audit row, a rate limit or a
page that opens for the first time all happen behind a function that is
honestly `Read`. A shadow run that reads for real by class would do those on
every source, every attempt.

Three more things in the code make "real read" wider than it sounds. `fetch`
follows redirects to any host, so a real GET to an allowed host can land on one
that is not. External functions are swapped once when the sandbox is built, with
no per-call check. And a simulation's `Scope` is a made-up workspace, so a real
read would be keyed to nothing the tenant owns.

## Decision

- **A function is real in a shadow run only if its pack says so.**
  `FuncSpec.Shadow` is a reason: what the function reads and why it leaves
  nothing behind (no receipt, seen mark, audit entry or quota). Empty is the
  default and means simulated. It is allowed on `Read` and `External`, forbidden
  on `Compute`, `Write` and `Irreversible`. The declaration lives on the spec
  because only the author knows what the handler does; a host flag would be
  right for one deployment and wrong for the next.
- **`Real` can only narrow.** The gate decides real for a `Read` iff
  `Simulation.Shadow` is set, the spec declares `Shadow`, and `Real` (when
  present) agrees. Before, `Real` alone freed a `Read`. That is a breaking
  change, taken on purpose: a looser rule would keep the hole this ADR exists
  to close, and the only host that used it is this repository's own.
  `Write` and `Irreversible` are never real, whatever is set by hand.
- **`Shadow.Reach` is the seam for External.** An External function is real only
  if `Reach` is set and, per call, every `Targets` entry passes it. The check
  is per call because the sandbox is built once and the host a call is headed
  for is only known when it is made. No targets means not real, not "probably
  fine". `Reach` is also what the tenant's allowed hosts are enforced through.
- **Real is tried before the pack's `Simulate` for such a call.** The order is
  scenario, real, `Simulate`, gap. Otherwise a `Read` that has a pure `Simulate`
  never reaches the real system and the shadow run would read nothing. A
  scenario answer still wins: the author can pin a call on purpose. A target
  that is not reachable falls back to `Simulate`, then a gap.
- **`fetch` does not follow a redirect to another host in a simulation.** A GET
  allowed for host A that is answered with a redirect to B would otherwise read
  B for real. The error names the host, so the model (and the report) say why.
- **The built-in audit is a pinned table, not a promise.**
  `TestShadowStanceOfBuiltinPacks` holds, by function name: `fetch` declared
  (GET without a body, hosts only through `Reach`, no cross-host redirect); `http`
  and OpenAPI routes not (the method is free); `help`, `skillList`, `skillGet`
  not (a pure `Simulate` says the same); `projectList` and `projectGet` not,
  and gain a pure `Simulate` (they had no stance, a hole in `SimulationGaps`);
  the workspace reads not (the tree is shared with simulated writes, so a real
  read after a simulated write would answer from the wrong world); `secret` not
  (backends audit a read, and a secret in a report is a leak); `documentSearch`
  and the stores not (the backend is unknown to the pack); MCP read-only tools
  not (`readOnlyHint` says nothing about audit or rate limits); browser reads not
  (the page they read was opened by an External call that is never real), and
  `mark`, `unmark`, `ask`, `askMarks` change the page or spend money; `wf.*` is
  Write; effects never. Declaring is a decision about a backend, so a host does
  it for its own with `DeclareShadow(pack, reason, names...)`, which panics on
  an unknown name or a class that cannot carry it. `ShadowGaps` flags a
  declaration on the wrong class or with a reason too short to mean anything.
- **A shadow run is a kind of simulation, not a flag on one.** It is the
  scenario format plus a `shadow: {hosts}` block; its inputs come from the
  request (real instances of the same definition: ids, or a window, at most 20),
  never from the file. Per source the engine snapshots, through the `Redactor`,
  the start input (the first inbox row, or the foreign input when a webhook
  started it), the origin, signals with their offsets, and the start time that
  becomes the virtual clock. A webhook source keeps its origin: otherwise
  foreign text becomes trusted human text and an address in it stops asking. A
  child instance is refused as a source for the same reason. `Simulate()` and
  `POST /v1/simulations` refuse a shadow scenario and point to the shadow
  entry; one door per kind keeps a production read from starting by accident.
- **Defences are the real ones, state is not.** `Validate`, the policy, taint
  and approvals run as in production. An approval is answered only by the
  scenario; unanswered, the instance waits. Effects give a receipt and stage
  nothing, even when the target is a host the run may read: `Deliver` is never
  called. Nothing is written to approvals, agents, the outbox, events or
  webhook deliveries. The scope is the tenant's, so a real read is keyed to
  what the tenant owns, and the clock starts at the source's own start.
- **Its report is production data, and so is its role.** A new role `shadow`
  (and admin) starts, reads, lists and deletes shadow runs. The `simulator` role
  sees none: the single-run read answers not found for the kind (which covers
  coverage), the list filters it. The engine enforces this, not only the API,
  because the authoring assistant holds `simulator` and must never be able to
  read a customer's data through the tool built to check its own work. Reports
  go through the redactor; sources, results and hosts are never logged. A shadow
  run expires (`ShadowRetention`, default 14 days) and a sweep deletes it.
- **Money is capped by a ledger the report does not feed.** A tenant has a
  monthly shadow budget, unset means every shadow start is refused (fail
  closed), and so is a definition (or an agent it may call) without pricing,
  because an unpriced call would never meet any cap. Each model call is checked against the ledger and the definition's
  per-run limit (per attempt, so up to three times over
  with retries; the ledger is the bound that holds) before it is made and recorded after, outside the job's
  transaction: a job retries up to three times and each attempt spends. The
  ledger is its own table, because summing the runs' own cost would shrink the
  month's spend when retention purges a run. Agent budgets and tenant usage are
  never touched.
- **The real instance is the baseline.** Per source the engine snapshots what
  the real instance did (status, output, the call names in order, effects,
  approvals, children, whether it ended) and the report says where the shadow
  run differs: the first differing call, effects only one side made (matched by
  name and canonical arguments), approvals, counts.
- **Replay stays separate** (phase 2.2b). Source resolution and the diff are
  written so replay can reuse them; the two answer different questions (what
  would a new version do with these inputs, against what did this instance
  answer).

## What it cannot do

- **Read your writes.** A simulated write followed by a real read of the same
  record reads the old state. That is why the workspace pack is not declared and
  why a script that writes then reads is only as true as the answer a scenario
  gives for the write.
- **Prove a declaration.** `Shadow` is an author's claim about a backend. A
  wrong claim reads production on every source. The default being empty, the
  pinned table, and the cap of 20 sources are what bound it; nothing checks it.
- **Reproduce a changing world.** Real reads happen now, against inputs from
  the past. The diff against the real instance is evidence, not a verdict.

## Consequences

- A host that used `Real` to free a `Read` now has to declare it. The tag
  message of the core release says so.
- Every pack author who wants shadow runs to be useful states a stance on
  their `Read` functions, and the default costs them nothing if they do not.
- Shadow reports are a second class of stored data with its own role,
  retention and ledger. That is more to operate and it is the price of reading
  production.
- The prompt does not change: a shadow run's system prompt is the production
  one, and the prompt goldens stay byte-identical.

## What would change our mind

- A declared function that turns out to leave a trace on a source. The remedy is
  to take the declaration back and add the trace to the audit table, not to
  add a second flag.
- A need to read something this table forbids (the workspace, a secret). That
  needs a way to read a consistent world (a snapshot), not a looser rule.
- Reports that must outlive the retention. That is a different product (replay
  corpus) with its own redaction, not a longer expiry.

## Revisions

- 2026-12-14 — Written before the build (Phase 2.5 PR0). Extends
  [ADR-0025](0025-simulation-is-a-gate-seam-that-fails-closed.md), whose
  "a Read function whose handler is real under a permissive `Real` can still
  observe the host" is the cost this record removes. Status moves to Working
  when the build ships.

- 2026-12-14 — Built (PR #126 to #133). From the reviews: a redirect must
  pass `Reach` again even on the same host; a simulated `fetch` refuses
  method-override headers (core v0.16.1); an unpriced definition is refused;
  deleting a shadow run stops it; the diff compares only calls that were
  answered, clips arguments alike on both sides, takes an agent's first turn,
  and names what it compared only in part (`limited`).

- 2026-12-14 — Correction found while designing replay
  ([ADR-0033](0033-a-replay-answers-a-new-version-from-an-ended-instances-record-and-reports-where-it-leaves-it.md)).
  The real side read only call rows with `forgotten_at IS NULL`, taking
  "forgotten" for "replaced". A script that ends is forgotten, so for an ended
  instance the real calls came out empty and the diff compared the shadow run
  against nothing. The rows are evidence, not superseded ones; the filter is
  removed. Reports already stored are unchanged.

- 2026-12-14 — Phase 2.8 ([ADR-0036](0036-a-model-probe-runs-a-scenario-n-times-on-the-real-model-against-its-own-budget.md)),
  decided before the build. Shadow spend and model-probe spend share one
  ledger, `simulation_usage`, told apart by a `kind` in its key. Each has its
  own monthly budget, so a loop of probes cannot use up the shadow budget kept
  for checks before go-live. `ai` and `aiJSON` are freed in a shadow run only
  when the engine built the `ai` pack itself, not by function name, because a
  host that replaced it by name would otherwise reach an unmetered backend.
