# ADR-0021: The loop is a state machine; a phase is the unit that repeats

- **Status:** Exploring
- **Confidence:** Medium — built and tested, one consumer (the CLI)
- **Decided:** 2026-12-11
- **Last reviewed:** 2026-12-11
- **Consumers:** the CLI (through `Run`), and the future workflow engine
  ([ADR-0020](0020-workflow-engine-as-its-own-module.md)) through `Loop.Step`.

## Context

`Run` was a loop in one goroutine that held its position in local variables. A
process restart lost the run, and nothing could advance it one piece at a time.
The unit worth repeating after a crash is not the round: if the model *thinks*
again it writes a different script, and a call recorded for the old script no
longer matches. Thinking again is wrong, acting again on the stored script is
right.

## Decision

- **A phase is the repeatable unit:** Think (one model call) or Act (one script
  execution). Each ends by writing its step; the next phase is derived from the
  log (`viewRun`), not from memory.
- **`Loop.Step` advances one phase** and `Run` is a driver over it. The CLI and
  an engine share one code path.
- **Context is a function of the steps and the state.** The step log is the
  source; nothing else carries prompt content, so a run can be rebuilt after a
  crash. Steps that are not turns (`suspend`, `resume`) never reach the prompt.
- **Every step has a `Seq`**, allocated by the store, and a **`RunID`** that a
  user message starts and a resume does not. `StepIndex` repeats
  ([AGENTS.md](../../AGENTS.md)); `Seq` does not, and is what a call is keyed by.
- State persists across runs through the `SessionStore`, not a `run(args)`
  return ([ADR-0017](0017-scripts-keep-data-in-state.md)).

## Consequences

**Buys.** Resumable runs; one implementation of elision and compaction; replay
and debugging read the log.

**Costs.** A phase boundary is a store round trip per phase; `StepStore`
implementations must now hand back a `Seq` for every step; a corrected
turn ([ADR-0012](0012-a-thrown-turn-is-routine.md)) is now a step, so the log is
longer.

## What would change our mind

- A host needs to resume *inside* a script rather than rerun it
  ([ADR-0023](0023-suspend-as-the-one-way-to-wait.md)'s cost shows up).
- A second store implementation finds `viewRun` too slow on long sessions.

## Cost of change

High once an engine stores steps in this shape: the step types and `Seq` are
data. The `Step` signature is exported API.

## Revisions

- 2026-12-11 — Written from #39 (`Seq`, state across runs) and #40 (`Step`).
