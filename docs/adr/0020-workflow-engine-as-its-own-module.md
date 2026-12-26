# ADR-0020: The workflow engine is its own module beside the core

- **Status:** Exploring
- **Confidence:** Medium — built and tested end to end (a worker killed mid-phase recovers), not yet run by a user
- **Decided:** 2026-12-11
- **Last reviewed:** 2026-12-26
- **Consumers:** the workflow engine described in
  `docs/workflow/fachkonzept.md`, which does not
  exist yet. Today the only consumer of what Phase 0 prepared is the core's own
  CLI. "One consumer, unbuilt" is the warning
  [ADR-0002](0002-standalone-library-not-an-application.md) names.

## Context

A multi-tenant engine — durable agents that wait days for an approval, a job
queue, Postgres, an API, per-tenant budgets — needs things this library must
not carry: a database driver, a queue, a control plane. The core is a thin
library with optional packages ([ADR-0009](0009-thin-core-optional-packages.md))
and one other module already lives beside it for the same reason
([ADR-0018](0018-mcp-tools-as-sandbox-functions.md)).

## Decision

The engine is a separate Go module (`workflow/`) that depends on the core and
the core never depends on it. Where the core was in the engine's way, it was
rebuilt rather than worked around: Phase 0 turned the loop into a state machine
([ADR-0021](0021-the-loop-as-a-state-machine.md)), put one gate in front of
host calls ([ADR-0022](0022-one-gate-for-host-calls.md)) and made waiting a
suspension ([ADR-0023](0023-suspend-as-the-one-way-to-wait.md)). The CLI runs
on the same code, so the engine does not get a second, drifting implementation
of elision, compaction and retry hints.

## Consequences

**Buys.** The core stays free of Postgres and a queue; the engine can version
and break on its own; the shared loop keeps one measured behaviour.

**Costs.** Two modules to release and keep compatible. Every seam the engine
needs (`Step`, `CallCache`, `Resume`) is public API of the core, so the engine's
needs shape it; a seam added for a consumer that never ships is dead weight.

## What would change our mind

- The engine needs a second core change that no other host wants: that is a
  fork wearing a module's clothes, and the engine belongs in its own repository.
- Phase 1 is not started within a few months: the seams were guesses, and
  should be re-read against what a real worker needs.
- A customer needs workers to run inside their own network. Today every worker
  holds a Postgres connection, because River and pgstore reach the database
  directly, so a worker cannot run where only an outbound connection is
  allowed. The answer would be a seam between running a phase and committing
  it: the worker fetches the steps and the call record for a phase and returns
  its result over RPC to a controller that owns the database. It is not built,
  and it is cheap to leave unbuilt until someone asks. Writing the limit down
  now means a sales conversation does not discover it.

## Cost of change

Cheap before the engine ships (nothing depends on the module boundary), and the
core's new seams are the part that costs on removal: they are exported.

## Revisions

- 2026-12-11 — Written. Phase 0 of the Fachkonzept (#39–#46) shipped the core
  half; `workflow/` itself is not started.
- 2026-12-12 — Phase 1 shipped the module (#49–#53, #55, #56): Postgres stores,
  the `agent_phase` worker, approvals and input, budget, HTTP/SSE and the
  `workflow` binary. It requires the released core (v0.10.1) and builds with
  `GOWORK=off`. Confidence Low → Medium: an end-to-end test SIGKILLs a worker in
  the middle of a phase and a new one finishes the agent with every side effect
  run once. CI still only builds it; its tests need Postgres and run locally.
- 2026-12-14 — Added the limit that every worker needs Postgres, and the seam
  that would lift it, to "What would change our mind". Nothing is built.
- 2026-12-26 — The engine left this repository and is developed elsewhere. The
  released versions up to `workflow/v0.15.0` stay available. The core keeps the
  seams it needs; the records about the engine (up to 0039) stay as history.
