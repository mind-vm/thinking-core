# ADR-0024: Outbox for effects: delivered iff the phase committed

- **Status:** Exploring
- **Confidence:** Medium — crash-tested (SIGKILL mid-phase, failed commit, rescued job), never run against a real mail or payment backend
- **Decided:** 2026-12-12
- **Last reviewed:** 2026-12-25
- **Consumers:** the workflow engine (`Options.Effects`), and any host that
  embeds it and sends mail, payments or webhooks of its own.

## Context

`Act` is at-least-once ([ADR-0023](0023-suspend-as-the-one-way-to-wait.md)):
a script runs before its phase commits, so a worker killed between a handler
and the commit, or a job River hands to a second worker, runs the side effect
again. The call cache narrows this for calls that finished, but its record is
written after the handler, in its own statement, so a kill in between still
repeats an irreversible call. The core cannot close the gap: the commit is the
engine's transaction, not the loop's.

## Decision

- **A function that must not run twice is an `Effect`, not a pack handler.**
  Its handler does no work: it stages `{seq, index, name, args}` in the phase
  and returns a receipt `{id, status: "queued"}`. The script never sees the
  outcome, because there is none yet.
- **The intent commits with the phase.** `commitPhase` inserts the `outbox`
  rows and their `outbox_effect` River jobs in the same transaction as the
  steps and the state. A phase that rolls back, is fenced by its epoch or
  crashes leaves no row and so no delivery: delivered iff the phase committed.
- **The receipt's call-cache record is deferred** (`Phase.DeferPuts`) and
  flushed in that transaction. Autocommitted, it would survive a rollback, the
  re-run would be answered from the cache, and the intent would be lost.
- **Delivery is at-least-once with a stable key** `agentID:seq:index`,
  the same on every retry and every re-run. The `Deliver` callback dedupes on
  it; retries back off, `Permanent(err)` or the last attempt fails the row and
  raises `effect_failed`.
- **The sweep re-offers rows that lost their job** (a discarded or deleted
  River job), the way it re-queues agents.
- **A diverged re-run fails the agent.** If a script that was already
  committed with an effect re-runs and makes a different call at that
  (seq, index), neither side can be delivered without lying to the script or to
  the world, so the commit is refused and the agent ends with the reason.
- Irreversible functions that are not Effects keep working, inline and
  at-least-once; the engine logs a warning once per function.

## Consequences

**Buys.** An effect is never sent for a phase that did not commit; a crash,
a fence or a rescued job cannot repeat it; the key lets the receiver make the
rest idempotent.

**Costs.** The script cannot branch on the outcome, only on the receipt. A
second table, queue and worker. Delivery is still at-least-once: a worker
killed after the receiver acted and before the row is marked delivered sends it
again, and only the receiver's dedupe on the key prevents a double effect. A
hard kill cancels pending rows but cannot recall a delivery already in flight.
Inline Irreversible host packs stay as unsafe as before; the warning is the
only pressure to convert them.

## What would change our mind

- Scripts that routinely need the result of the effect: the receipt is the
  wrong shape and the call should be a suspend with a callback instead.
- More than a handful of diverged-agent failures in a deployment: the
  all-or-nothing refusal is too blunt.
- A receiver that cannot dedupe on a key, which makes at-least-once
  unacceptable and calls for a different design.

## Cost of change

Medium. `Effect`, `Delivery` and `Permanent` are exported and a host's
callbacks are written against them; the `outbox` table and the key format are
visible to receivers. Moving a function out of the outbox back to a plain
handler is cheap, the other way is the point of the record.

## Revisions

- 2026-12-12 — Written from the Phase 1.1 outbox PRs (#60, #65). Closes the
  at-least-once gap [ADR-0023](0023-suspend-as-the-one-way-to-wait.md) leaves
  for effects.
- 2026-12-25 — An effect may be `Unrepeatable`: an attempt with an unknown
  outcome becomes `unclear` and waits for a person instead of being tried again.
  At-least-once stays the default. It narrows the gap for receivers that cannot
  dedupe; a person who says "retry" can still cause a second delivery.
