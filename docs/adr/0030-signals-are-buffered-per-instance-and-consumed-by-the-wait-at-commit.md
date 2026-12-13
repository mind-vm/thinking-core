# ADR-0030: Signals are buffered per instance and consumed by the wait at commit; triggers are rows

- **Status:** Working
- **Confidence:** Medium — implemented (PR #111 to #119), exactly-once delivery is race-tested under the row lock, the simulator is parity-tested against the engine, and the webhook endpoint survived a security review with path, signature, replay and cross-tenant attacks over real HTTP; nothing has run under production load
- **Decided:** 2026-12-13
- **Last reviewed:** 2026-12-13
- **Consumers:** `signal()` in workflow scripts, the signal API and CLI, cron
  and webhook triggers, simulation of signals, the diagram
  ([ADR-0027](0027-a-workflow-is-a-program-run-of-the-agent-loop.md),
  [ADR-0028](0028-children-are-agents-a-parent-waits-on-an-event-suspension.md),
  [ADR-0029](0029-the-diagram-is-derived-from-the-ast-calls-are-located-by-call-site.md)).

## Context

A workflow waits for the world as well as for children. Phase 2.3 shipped
`sleep` and `approve` but deferred `signal()` (an event from outside, with a
deadline), cron starts, and incoming webhooks to 2.4, because all three need an
entry surface the engine did not have
(`docs/workflow/fachkonzept-phase-2.md` §11, §15).

Three facts shape the design:

- A signal can arrive before the script reaches the `signal()` call, or while
  the instance is paused or between phases. A signal that is only delivered to
  an instance already waiting is lost in all those cases.
- Two writers decide the same thing: the sender (an API call or a hook) and the
  commit of the phase that ends in the wait. Whichever runs second must see
  what the first did, or an instance waits forever next to a matching signal,
  or one signal is delivered twice.
- A running script is re-run from the top after every suspension. A delivery
  must therefore be repeatable for the same call and never consumed twice.

River's periodic jobs are leader-local and in-memory: a schedule kept there
disappears with the process and cannot be listed, replaced per version, or
checked for a missed slot.

## Decision

### Signals

- **A signal is bound to one instance** (an `agents` row) when it is sent. The
  sender names the instance by id, or by business key. A key resolves to the one
  live instance holding it; none means 404 and nothing is buffered.
- **The buffer is a table, per instance, FIFO.** An unconsumed signal waits
  until a `signal(name)` of that name takes it. Several signals of one name are
  taken in `signals.id` order, one per call. The buffer belongs to the row, so
  it survives `continueAsNew`. At most 100 unconsumed signals per instance
  (beyond that: a state error, HTTP 429). A signal to an ended instance is
  refused (409), not buffered.
- **Consumed once, at commit, under the instance row lock.** The sender and
  the commit of the waiting phase both lock the instance row first (the
  ADR-0028 pattern), then decide. The commit side takes the oldest matching
  signal when it leaves the instance waiting; the send side delivers to an
  instance that is waiting for that name and has nothing pending, and for a
  paused one records a `pending_resume`, as `deliverToParent` does. Consumption
  is written in the same transaction as the delivery, and
  `UNIQUE(agent_id, consumed_seq, consumed_index)` makes a second consumption
  by the same call impossible.
- **Re-delivery is keyed by `(seq, idx)`.** Evaluating a call first looks for a
  signal already consumed by that `(seq, idx)` and hands out the same one. A
  phase that was dropped after delivery therefore gets the same payload again,
  and a rolled-back commit rolls back the consumption with it. Earlier
  `signal()` calls in a re-run come from the `CallCache`, as `wf.wait` does.
- **Exactly once inside the engine, at-least-once from the sender.** A sender
  that retries without a key may buffer twice. The API takes an
  `idempotency_key`; a webhook has its `Webhook-Id`. The same key with a
  different payload hash is a 409.
- **The payload is a JSON object of at most 64 KiB.** Missing means `{}`;
  `null`, arrays and scalars are refused. It is stored redacted.
- **A timeout returns `null`; it does not throw.** Waiting out the deadline is
  an expected outcome of a signal, unlike a refusal. No timeout waits until the
  instance is killed; the longest timeout is 365 days. The deadline is a
  `WaitDeadline` job inserted in the commit transaction, and it does nothing
  unless that exact call is still the open wait.
- **Names are declared at publish.** A name matches `^[A-Za-z0-9_.-]{1,64}$` and
  must be a string literal, so `CheckWorkflow` can extract the set into
  `definitions.signals`. Sending an undeclared name is a 422. The diagram gets a
  wait node named after the signal.
- **`signal()` is allowed only at the top level**, with the rules of
  `approve`: not inside an `all`/`race` thunk, not on the right of `||`, `&&`
  or `??`.
- **Payloads are foreign data.** `wf.signal` is `Untrusted`, so its payload is a
  taint source for addresses and targets, for the instance and its children.
- **Correlation** is by instance id or by business key. The key is
  `agents.correlation_key`, unique per (tenant, definition) among live
  instances (a partial unique index), set at start and later by
  `correlate(key)` in the script. `correlate` is staged like `stage`: its
  `Validate` refuses a malformed key, a key another live instance of the
  definition holds, and a key different from the one the instance already has
  (a key is not changed once set; the same key again is a no-op), all as
  errors the script can catch. The commit writes the key; if another instance
  took it between `Validate` and the commit, the unique index fails the phase
  and the retry's `Validate` refuses. The key is free again when its holder
  ends.

### Triggers are table rows, ticked by a periodic job

- **The source of truth is `cron_triggers`,** not River's scheduler. A periodic
  River job `trigger_tick` runs every 30 seconds, on the leader like the sweep,
  and fires every row with `next_fire_at <= now`
  (`FOR UPDATE SKIP LOCKED`, one transaction per trigger, at most 100 per tick).
  A row can be listed, replaced per version and replayed after a restart; an
  in-memory schedule can be none of these.
- **Exactly once per slot.** `trigger_runs` has `PRIMARY KEY (trigger_id, slot)`
  and the instance id is `uuidv5(trigger_id, slot)` with `ON CONFLICT DO
  NOTHING`, so two engines or a retried tick cannot start the slot twice.
- **Triggers are part of a version.** Publishing replaces the rows by name,
  keeps `next_fire_at` when the schedule is unchanged, and the trigger starts
  exactly its `source_version`. If that version is retired the slot is recorded
  `refused`; there is no fallback to another version. A new publish re-arms.
- **Schedule parsing** is `robfig/cron/v3` (five fields and descriptors) with an
  explicit IANA time zone, default UTC; `CRON_TZ=` in the expression is refused
  and a definition has at most 10 cron triggers. A schedule with a fixed hour
  is read on the wall-clock calendar (Vixie cron: once a day through both
  changeovers, a nonexistent spring time runs shifted forward); one over every
  hour and `@every` count instants.
- **Overlap and missed slots are per trigger.** Overlap: `skip` (default,
  recorded as `skipped_overlap`) or `allow`. Missed: `once` (default; one run
  for the most recent missed slot, with the count recorded) or `skip`. The input
  is static JSON written by the publisher and is trusted.

### Incoming webhooks

- **One route outside `/v1`:** `POST /hooks/{tenant_id}`. The bearer middleware
  exempts exactly the `/hooks/` prefix and nothing else.
- **Our own signed envelope only.** `{"action":"start","workflow","key","input"}`
  or `{"action":"signal","workflow","key"|"instance","signal","payload"}`.
  Adapters for specific senders come later and sit in front of this.
- **The signature covers the id.** Headers: `Webhook-Id` (1 to 200 characters,
  the same on every retry) and `Webhook-Signature: t=<unix>,v1=<hex>`, with
  several `v1` allowed during rotation. The MAC is
  `HMAC-SHA256(secret, t + "." + id + "." + body)`. Leaving the id out of the
  MAC would let an attacker replay a captured body under a fresh id, which is
  a new message to the idempotency store.
- **Replay window and idempotency.** The timestamp must be within five minutes.
  `inbound_messages` is keyed by `(tenant_id, message_id)` and keeps the body
  hash and the response for seven days. The same id and hash returns the stored
  response (`duplicate: true`); the same id with another hash is a 409.
- **Only an answer that took effect is remembered.** A refused call (a 403, a
  404 because the instance does not exist yet, a 409) is not stored, so the
  sender's retry with the same `Webhook-Id` can succeed later. The price: a
  captured signed request that was refused can be replayed inside the
  five-minute window and take effect then. Storing refusals would close that
  and also make a sender unable to retry past a transient refusal; we chose the
  retry.
- **Identical 401s.** An unknown tenant, a bad signature and a stale timestamp
  return the same status and body, so the endpoint does not say which of them
  was wrong. A verified but disallowed call is 403; an oversized one is 413.
  Cheap checks (size, header shape, timestamp) run before any database access;
  comparison uses `hmac.Equal`. Bodies and secrets are never logged.
- **Authorization is per definition.** A start needs `triggers.webhook.start`
  on the latest version. A signal needs its name in `triggers.webhook.signals`
  of the instance's pinned version. The API's signal routes need the admin or
  the `signaler` role, limited by declared names.
- **Secrets** are stored in clear, as for outgoing webhooks. Rotation adds a new
  secret; the previous one expires after 24 hours; at most two are active.
- **Foreign input is a taint source.** Workflow input is normally trusted text
  (the user step), which is wrong for a third party. A webhook-started instance
  has `StartSpec{Foreign: true}`: the user step is the constant "(started by
  webhook)", the data lives only in `state.input`, and `agents.foreign_input`
  keeps the original. The taint history reads it as a source for the instance
  and its children. An input address from the control API stays trusted.
- **Rate limiting** belongs to the proxy in front, and is documented, not built.

## Consequences

**Buys.** A signal sent early is not lost. Delivery is exactly once inside the
engine and repeatable per call. Triggers are listable rows that survive
restarts and are exactly once per slot. The webhook surface is small, and a
captured request is useless a second time.

**Costs and limitations.**

- The commit and the sender both decide a delivery, so the row lock order is
  load-bearing; a race test with hooks must run in CI.
- A buffer that outlives `continueAsNew` means a signal sent in round one can
  satisfy a `signal()` in round two. Idempotency keys are the answer for
  senders that care.
- A cron start can be up to 30 seconds late.
- `/hooks/` is the first unauthenticated route. Everything depends on the
  signature check and on the bypass attempts in the PR 6b tests.
- A trigger is pinned to a version; retiring it stops the schedule until the
  next publish.
- `suspend` today always means "waiting for agents". Signals add a second
  waiting reason, so every place that maps a suspension to a reason must read it
  from the payload.

## Deferred

- Source-specific webhook adapters.
- Reacting to a signal inside `when`/handles in the diagram.
- Rate limiting in the engine.
- Triggers on engine events ("agent X finished").
- Migrating a waiting instance to a newer version, `version()` and the dry run:
  [ADR-0031](0031-migrating-a-waiting-instance-rewrites-its-script-after-a-replay-proves-it.md),
  because rewriting a stored script breaks "steps are immutable" on purpose.

## What would change our mind

- A race that the row lock does not close: an instance waiting beside a
  matching unconsumed signal, or one signal delivered twice. The consumption
  would move into a single statement or a queue.
- Senders that need ordering across names, or a buffer shared by several
  instances.
- A need for sub-30-second schedules or sub-second start latency, which would
  put a timer in front of the table.
- Webhook senders that cannot sign the body with our envelope.

## Cost of change

Low until `workflow/v0.6.0`. Then Medium: the table shapes, the envelope and the
MAC are contracts with senders.

## Revisions

- 2026-12-13 — Written before the implementation (Phase 2.4, PR0).
- 2026-12-13 — Implemented (PR #111 to #119). Changes from the plan: payloads are refused at the door when their delivered form would exceed the per-call cap; JSON object keys are taint sources; redaction is value by value; fixed-hour cron schedules follow Vixie-cron daylight-saving rules; the tick runs in its own queue; a tenant id in the hook path is canonicalised before use.
