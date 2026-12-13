# ADR-0031: Migrating a waiting instance rewrites its script, after a replay proves it

- **Status:** Exploring
- **Confidence:** Low — the proof is tested against the cases below and the apply against races, but no instance has been migrated under load, and the proof is only as strong as the call cache is complete
- **Decided:** 2026-12-13
- **Last reviewed:** 2026-12-13
- **Consumers:** `Engine.MigrateInstances` / `PlanMigration`, `POST
  /v1/definitions/{id}/migrations`, `workflow migrate-instances`, `version()`,
  the live diagram state
  ([ADR-0023](0023-suspend-as-the-one-way-to-wait.md),
  [ADR-0027](0027-a-workflow-is-a-program-run-of-the-agent-loop.md),
  [ADR-0029](0029-the-diagram-is-derived-from-the-ast-calls-are-located-by-call-site.md),
  [ADR-0030](0030-signals-are-buffered-per-instance-and-consumed-by-the-wait-at-commit.md)).

## Context

A workflow instance can wait for weeks (a signal, an approval, a `sleep`). The
code that was right when it started may be wrong by the time it wakes, and a
published version is immutable: fixing the code means a new version, and the
waiting instances keep running the old one.

An instance does not run its definition's code. It runs the script *its log
holds*: the `execute_js` step the suspension names, with a copy on the run's
user step. A wait suspends the script and it is run again from the top, every
call before the wait answered from the call cache by `(session, seq, index)`.
Changing `agents.definition_version` alone therefore gives an old script with
the new version's packs and policy, which is wrong in a way nobody sees until
it wakes. Moving an instance means rewriting that step. That breaks "steps are
immutable", and it is the one place the engine does.

The product owner approved doing it, after a proof, on 2026-12-13.

## Decision

- **The rewrite is allowed only after a replay proves it.** The proof runs the
  new code over a copy of the instance's current run (real Seqs, the real call
  records, the instance's grants and approvals, an in-memory step store) with
  no model and no handler that the record does not answer. It holds iff every
  call before the wait was *delivered from the record without error* (a record
  that merely matches is not enough: a policy that would now refuse it, a
  tighter cap or a changed `Validate` each give the script an error where the
  instance got an answer, and a `catch` could then do the side effect again)
  and the new code suspends at the same `(seq, index, name)` with the same
  payload (the same signal name and timeout, the same approval question, the
  same sleep duration). Anything else is *divergent*, with the call index,
  what it was, what it is, and the line in the new code.
- **The proof is run again inside the apply.** One instance is one transaction:
  lock the row (`FOR UPDATE`, as every writer does), check
  `agents.version` equals the one the plan was made against, re-run the proof
  on the locked state, and only then rewrite. The fence catches an instance
  that moved (a signal taken, a pause); the second proof catches what the row
  version does not carry (a cached record gone, an agent version killed since).
  A plan is a hint, never a licence.
- **What is written.** The script step's content and the user step's
  `tool_args.script`, from the same redacted text the proof ran;
  `definition_version = To`; `agents.version` bumped, which fences out a phase
  that began before and would commit against the old script;
  a `migrated` event `{from, to, from_code_hash, code_hash, by}`. `run_version`
  is **not** touched: `version()` answers the version the run started with, so
  the replay after the wake takes the branches the first half took. Open
  approvals keep the script text they were asked in (they are history), wait
  deadline jobs and call-cache keys are unchanged because `(seq, index)` is.
- **The diagram follows.** The instance's diagram is its definition version's,
  so it is the new version's the moment the row moves. Placing a run on a
  diagram is by call *site*, and sites are positions in the code of the time,
  so the apply writes each call's last `call` event again, after `migrated`,
  with the sites the proof saw in the new code (the fold takes the latest
  account of a call; the replay after the wake would not report them again,
  `call_accounts` holds them), and replaces the run's `branch_accounts` rows
  with the proof's `when()` evaluation (the fold ignores branch events from
  before the last `migrated`). The live stream sends `run.start` again and the
  whole picture when the code hash under it changes; the message has no field
  for the hash, a client reads it from `flowit-state`.
- **Only the tenant's token may do it**, dry run included (a plan reads every
  instance's log), at most 200 instances per request, `dry_run` mandatory in
  the API body. Instances that are running, ended, retired-target, of another
  definition or version, or paused with an answer not yet taken are *skipped*
  with the reason; the rest of the list goes on.

## What it cannot prove

- **Marked (Sensitive) calls.** Their arguments are not stored, only that they
  ran, so the record cannot tell the call the instance made from the one the
  new code makes. A marked call before the wait makes the instance divergent
  ("cannot be proven"), whatever the new code says.
- **A wait raised by a pack's own function.** Only `wf.wait`, `wf.signal`,
  `sleep` and `ask` are known to do nothing but raise their wait; another
  function that waits from inside its handler may have done something first.
- **Code after the wait.** Not examined at all: the instance has not run it.
  The new version's author owns it, and `version()` is how they keep a branch
  for runs that started before.
- **What an approver sees.** An open approval keeps the script text and
  question it was asked in; after a migration the approver still reads the old
  version's, while the instance wakes in the new one's. The approval's own
  arguments are proven identical, the surrounding code is not shown.
- **Children already started.** They keep their versions; only the parent's
  script moves.
- **Watched instances** count their completion against the version they hold
  when they complete.

## Consequences

- The log of an instance is no longer append-only in two rows. Nothing else
  rewrites a step; the apply refuses to commit unless exactly those two steps
  changed, and `TestMigrateApply_*` asserts the step count is the same.
- `migrated` is on the feed, so an investigation can see that the script an
  instance woke with is not the one it started with.
- A fleet is migrated per instance, so a failure of one is its result
  (`failed`, with the reason, and nothing of it written). There is
  no all-or-nothing mode: an instance that cannot be proven is not a reason to
  hold the ones that can.
- The proof holds the instance's row lock for as long as the new code takes to
  reach its wait. Every read it makes goes through the transaction that holds
  the lock, never the pool: writers queued on that lock hold pool connections,
  and a proof waiting for another one would wait for them forever. Each
  instance's apply is also bounded (two minutes, `lock_timeout` 10 s), so a
  stuck one is a `failed` result and not a stalled engine.
- The target version's row is read `FOR SHARE` under the agent's lock, so a
  `KillVersion` since the plan is seen and the instance is not moved onto a
  retired version.
- A version that stops accepting by webhook a signal the instance is waiting
  for is divergent: the proof looks at the script, not at who may send.

## What would change our mind

- An instance that wakes and does something the proof said it would not: the
  record is not as complete as assumed, and the proof would need the calls'
  arguments stored.
- A need to migrate instances that are *running*. That needs a different
  mechanism (stop at the next wait), not a looser proof.

## Revisions

- 2026-12-13 — Written with the implementation (Phase 2.4 PR10); the dry run
  shipped as PR9.
