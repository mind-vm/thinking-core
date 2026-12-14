# ADR-0033: A replay answers a new version from an ended instance's record and reports where it leaves it

- **Status:** Working
- **Confidence:** Medium — built and reviewed (each rule has a test that fails when the rule is removed); the record's completeness, the index-shift behaviour and the privacy of raw reads at job time have not met a real tenant
- **Decided:** 2026-12-14
- **Last reviewed:** 2026-12-14
- **Consumers:** the workflow engine's replays (`POST /v1/replays`,
  `workflow replay`), the `replay` role, `scenario.FromCase`, the case export
  ([ADR-0025](0025-simulation-is-a-gate-seam-that-fails-closed.md),
  [ADR-0026](0026-simulations-are-jobs-over-in-memory-runs.md),
  [ADR-0031](0031-migrating-a-waiting-instance-rewrites-its-script-after-a-replay-proves-it.md),
  [ADR-0032](0032-a-shadow-run-reads-for-real-only-what-a-pack-declares-side-effect-free.md)).

## Context

A shadow run asks what a new version would do with real inputs, and answers
with fresh reads. It cannot say where the new version leaves what production
actually did, because the world it reads has moved on. The engine already keeps
an account of that: every gated call of a script is stored in `pack_calls` by
(script step, call index), with a hash of its arguments. Migration
([ADR-0031](0031-migrating-a-waiting-instance-rewrites-its-script-after-a-replay-proves-it.md))
uses that account for a *waiting* instance. Nobody uses it for an instance that
has ended, which is where the regression tests of a team come from.

Two facts of the code shape the answer. The record holds a hash, not the
arguments, so it can answer "same call?" but cannot be shown. And a script that
ends is *forgotten*: its rows are marked, never deleted. "Forgotten" means done,
not superseded. A reader that skips forgotten rows sees nothing of an ended
instance.

## Decision

- **Scope: ended top-level workflows, no model.** A replay re-runs a
  completed, failed or killed workflow instance against another version of
  the same definition. Agents are refused and pointed to a shadow run: an
  agent's calls follow what its model wrote, so a changed prompt leaves the
  record at its first different call and the rest is gaps. Whether a prompt is
  still good is a question of frequencies, which is the model probe (2.2a, it
  needs a key). Waiting instances are refused and pointed to a migration dry
  run, so the two features divide the work. Children and instances that
  continued as new are refused. `Scenario.Replay` stays refused for agents in
  `Validate`, so 2.2a can add it later behind the shadow meter.
- **The record is a `Simulator`, answered by identity.** A recorded call
  answers a replayed call only when it sits at the same index and
  `CallRecord.Answers` says it is the same call (name and exact arguments; a
  marked Sensitive Write matches by name only). That one definition is the same
  the outbox and the migration use. The identity check is the guard, not the
  position: after a divergence a later call whose identity still holds is
  still answered from the record, and one that does not falls to the scenario,
  the pack `Simulate`, or a gap. No core change is needed, because the
  scenario `Simulator` is asked first for every class.
- **Engine-owned calls are never answered from the record.** `wf.*`, `sleep`
  and `ask` drive stages, spawns, waits and signals through their own
  `Simulate`. Answering them from a row would skip the engine's own state. They
  are still judged by identity.
- **One judgement with migration.** The per-call verdict of migration is
  extracted and shared. Migration is strict about a marked Sensitive Write
  (arguments are not stored, so it cannot prove them); replay is not strict,
  names the case as `limited`, and does not call a Sensitive non-Write call
  without a row a divergence: those are never recorded, so absence proves
  nothing. The report names the first difference by index. A call that now
  exists and was never recorded is a divergence, not a gap, because a new call
  is exactly what a new version is supposed to show.
- **Determinism comes from the record.** The clock starts at the program
  step's recorded clock and `Math.random` starts at its recorded seed. Without
  that, a script that reads `Date.now()` or draws a number diverges from its
  own history. A seed of zero means the production fallback, computed from the
  real instance id and not the simulation's.
- **Inputs are read raw at job time, snapshots are redacted at POST.** The
  record compares argument hashes. A value the redactor masked would turn
  every argument built from it into a false divergence, so the job reads the
  start input, signals, approvals, children and the record from their
  production tables. The POST stores only the redacted real side and a
  fingerprint of the record. The raw data stays where it already lives, is held
  in memory the way the engine holds it to run the instance, is never logged,
  and the report leaves through the redactor. If the fingerprint changed
  between POST and job, the run fails and says to queue it again. Values the
  engine redacts at rest (a webhook's foreign input, an `ask` answer) can still
  diverge, and the report says so in `limited`.
- **A third kind of simulation, a third role.** `kind = 'replay'` beside
  `scenario` and `shadow` ([ADR-0026](0026-simulations-are-jobs-over-in-memory-runs.md)).
  The existing reads filter their own kind, so a replay is invisible to the
  simulator and to shadow reads without new code. A new role `replay`; a
  holder of `shadow` or admin may replay too, because they already see the same
  class of data (real inputs and real answers). `simulator` never, enforced in
  the engine: the authoring assistant holds it and must not read a customer's
  data through the tool built to check its own work. Sources are bounded by
  jobs, not money (50), because there is no model and no live read. A replay
  expires like a shadow run (default 14 days) and shares the active-run quota.
- **Outcomes reuse the shadow diff.** Status, output, call names, effects,
  approvals and children are compared as in
  [ADR-0032](0032-a-shadow-run-reads-for-real-only-what-a-pack-declares-side-effect-free.md),
  after redaction on both sides. The re-run side is still named `shadow` in the
  JSON; renaming it would break the wire for no reader's benefit.
- **A replayed case can be exported as a scenario file.** The record answers
  for production, but a team wants a regression test that runs in CI with no
  database. The export writes name, input, origin, start, per-function
  `sequence:` answers in call order (`when:` cannot be used, the arguments are
  only hashed), signals, approvals and child outputs, and takes its
  expectations (status, output, effects, approvals) from the *real* side,
  because production was right by definition. It passes every value through the
  redactor, is capped at 1 MiB, is limited to `replay`, `shadow` and admin, and
  begins with a header that says it contains production data and lists what it
  could not carry (unrecorded Sensitive calls, `Math.random`). This is how
  "fakes from recorded answers" (Fachkonzept §9) are built.

## What it cannot do

- **Survive an inserted call.** The record is keyed by index. One new call,
  even a log, moves every later index. The report names the first divergence;
  after it only calls whose identity still holds are answered from the record.
  This is the rule the outbox and the migration already apply.
- **Prove a Sensitive call.** Marked Sensitive Writes are checked by name only.
  Sensitive reads were never recorded and are answered by the scenario or are a
  gap, failing closed.
- **Replay what redaction removed.** Values redacted at rest cannot be
  reproduced exactly. The report says so instead of hiding it.
- **Reproduce time to the millisecond after a wait.** The real resolution time
  and the simulated signal offset can differ slightly. Only an exact
  `Date.now()` after a wait is affected.

## Consequences

- The shadow diff's real side was wrong for ended instances. It filtered
  `forgotten_at IS NULL`, and a finished script is forgotten, so the real
  calls of an ended instance came out empty. The tests hid this by inserting
  rows by hand. It is fixed with this work (see
  [ADR-0032](0032-a-shadow-run-reads-for-real-only-what-a-pack-declares-side-effect-free.md)
  Revisions) and a bullet in `AGENTS.md`.
- A migration (0025) widens the `kind` check. No core change and no core tag.
- A third class of stored data holds production-derived reports, with a role
  and a retention of its own. The exported case is a second copy, outside the
  engine's retention, in somebody's repository. The header, file mode, role
  gate and a human who commits it are the mitigations. If redaction proves too
  weak there, the remedy is a field allowlist for cases, not a longer
  retention.
- The prompt does not change. A replay never calls a model.

## What would change our mind

- Index-shift making most real replays diverge at once. That needs a
  call-site key in the record (a core change to `CallRecord`), not looser
  matching.
- A need to replay agents against their recorded model replies. That needs the
  step stream to separate model turns from `answer()` responses and the replies
  not redacted at rest; both are decisions of their own.
- Exported cases leaking data the redactor does not recognize.

## Revisions

- 2026-12-14 — Written before the build (Phase 2.2b PR0). Extends
  [ADR-0031](0031-migrating-a-waiting-instance-rewrites-its-script-after-a-replay-proves-it.md)
  from waiting to ended instances and answers the "Replay stays separate" note
  of [ADR-0032](0032-a-shadow-run-reads-for-real-only-what-a-pack-declares-side-effect-free.md).
  Status moves to Working when the build ships.
- 2026-12-14 — Built (Phase 2.2b PR1 to PR6). Status moves to Working,
  Confidence to Medium. The build changed three details of the plan: a race
  loser is a child that never ends (not an error, which made `race()` pick the
  wrong branch), a recorded handler error is delivered raw, and an instance
  killed while it waited stays suspended at that call. The case export is
  `scenario.FromCase`, `Engine.ReplayCase`, `GET /v1/replays/{id}/runs/{run}/case`
  and `workflow replay --export`; it expects what production did, never what the
  replayed code did.
