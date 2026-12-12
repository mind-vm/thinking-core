# ADR-0023: Suspend is the one mechanism for waiting

- **Status:** Exploring
- **Confidence:** Medium — verified in the CLI and in the engine across a
  worker restart and a mid-phase SIGKILL; not yet under real use
- **Decided:** 2026-12-11
- **Last reviewed:** 2026-12-12
- **Consumers:** the CLI (approvals and `ask()`), and the future engine
  ([ADR-0020](0020-workflow-engine-as-its-own-module.md)) for waits of days.

## Context

An approval, an `ask()` and a sleep are the same event: the script needs
something no goroutine should hold a connection for. goja has no continuations
([ADR-0007](0007-goja-synchronous-runtime.md)), so a script cannot be frozen
and thawed. It can, however, be stopped and run again.

## Decision

- A call that must wait returns a `SuspendError`; the gate records a
  `Suspension` in a **field** and `Interrupt`s the runtime. The interrupt value
  is not trusted, because the timeout and context watchers overwrite it.
  Interrupts cannot be caught, so `try`/`catch` and `finally` do not run.
- **The script is abandoned, not paused.** On resume the stored script runs
  again from the top; gated calls before the wait replay from a `CallCache`
  keyed by (session, `Seq`, index). Write and Irreversible calls are always
  recorded (a Sensitive one as a bare "done" marker) and never re-run; a
  diverging re-run is an error.
- **A `Resolver` answers in-process** (`Run`); `Step` takes `StepRequest.Resume`.
  The log holds `suspend` and `resume` steps under one `RunID`. Time and
  randomness are pinned per script so the re-run takes the same path.
- `sleep()` is an opt-in `SleepPack`, so the core prompt stays unchanged.

## Consequences

**Buys.** Waiting costs no goroutine and survives a restart if the cache does;
CLI and engine share one path; a person's yes cannot make a write happen twice.

**Costs.** A re-run costs time and repeats unguarded globals and `finally`
(AGENTS.md); a handler that throws a goja value after a side effect escapes the
cache; pack-local state is lost on a hit in a new process; the default cache is
in memory, so a restart without a shared cache repeats earlier calls.

## What would change our mind

- A script whose re-run diverges often enough that the "different path" error
  becomes a routine failure.
- A host that needs sub-second waits in volume: the re-run is the wrong price.
- Running the engine across a real restart shows the cache must be part of the
  step store.

## Cost of change

Medium. The mechanism sits behind `Step`/`Resume` and two step types in the
log; stored `suspend`/`resume` steps would need reading for as long as old
sessions exist.

## Revisions

- 2026-12-11 — Written from #44 (sandbox), #45 (loop) and the CLI PR (#46).
  Touches [ADR-0007](0007-goja-synchronous-runtime.md), which says so in its
  own Revisions.
- 2026-12-12 — Exercised by the workflow engine (Phase 1): an approval waits in
  Postgres with no goroutine, survives a worker restart, and a decision resumes
  the stored script with earlier calls replayed from the Postgres call cache
  (#53, #56). Confidence Low → Medium.
