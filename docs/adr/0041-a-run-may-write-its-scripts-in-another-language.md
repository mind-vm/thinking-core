# ADR-0041: A run may write its scripts in another language

- **Status:** Exploring
- **Confidence:** Low — one model solved 16 of 16 data tasks on the real loop; harder tasks and other models are open
- **Decided:** 2026-12-24
- **Last reviewed:** 2026-12-24
- **Consumers:** the Python adapter of `mind-vm/gpy`

## Context

[ADR-0004](0004-code-as-action.md) chose JavaScript because goja runs it inside
the process and models write it well. Two reasons to want another language have
come up since:

- **Memory.** goja has no memory limit per script. In one test a script allocating
  1 GB ran to its end; gpy, a Python interpreter in Go, stopped the same
  script at 64 MB. A host with many tenants can only watch the whole process.
- **Readers.** Some hosts have users who read and change Python, not JavaScript.

What does *not* speak for it is the model. Writing files (180 runs) and
answering questions about data (192 runs, every answer right in both languages)
showed no difference between the two.

## Decision

**`Config.Language` replaces the language of the scripts and nothing else. Nil
is JavaScript, byte for byte what it was.**

- **The sandbox stays the engine.** An implementation executes its script within
  an execution of the sandbox, so the gate, policies, approvals, replay, the
  pinned clock and `answer()` are the ones we have, not a second copy.
- **Only the edges know**, as in [ADR-0040](0040-a-script-may-travel-as-the-argument-of-one-native-tool.md).
  A reply is stored in the one form there is, so a stored script is fenced as
  `javascript` whatever it is written in.
- **State is opaque to the loop.** The language says what to keep and describes
  it for the model. Python keeps its variables, because models expect them:
  6 of 7 failed Python scripts in the data test used a variable of an earlier one.
- **A failed script may keep what it did**, if the language returns a state with
  the error. For variables that is what a notebook does.
- **The loop's messages have one source**, the JavaScript wording. `say` exchanges
  the words, and a test fails if one is missed.
- **`UserOutput` and `ReplyAdapter` are refused** together with a language: both
  speak JavaScript.

## Consequences

**Buys.** A second language without a second loop, and no dependency on it here.

**Costs.**
- Packs describe themselves in TypeScript. A language needs its own
  declarations, by hand.
- `AnswerCheckInput.State` and the state of a session are only readable to the
  language, and `data_update` events are not sent.
- `blocks`, the fenced blocks beside a script, are not passed on.

## What would change our mind

- A measurement on the real loop shows Python solving clearly fewer tasks.
- goja gets a memory limit and nobody asks for Python: then this is weight.

## Cost of change

Low. One optional field and one interface, used by one adapter.

## Revisions

- 2026-12-24 — Written and built.
- 2026-12-24 — Probed on the real loop: GLM-5.3 Flash, 16 data tasks, all solved in Python and in JavaScript. In 9 of the 13 Python runs with more than one script a script used a variable of an earlier one.
