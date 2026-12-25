# ADR-0042: Workflows move to Python, JavaScript ends

- **Status:** Exploring
- **Confidence:** Medium — the lead example and eleven of the engine's own scenarios give the same reports in both languages; nothing has run in production
- **Decided:** 2026-12-25
- **Last reviewed:** 2026-12-25
- **Consumers:** the workflow engine; the Python adapter of `mind-vm/gpy`

## Context

A workflow is a program a company keeps for years, and people who are not
developers read it. JavaScript was not chosen for them, it came with goja
([ADR-0007](0007-goja-synchronous-runtime.md)), and so did goja's limits. The loop can already run
scripts in another language ([ADR-0041](0041-a-run-may-write-its-scripts-in-another-language.md)).
The engine could not: checks, wrapping and diagrams read JavaScript.

The concept is [fachkonzept-sprachen.md](../workflow/fachkonzept-sprachen.md)
(German), with the reasons for each point below.

## Decision

**Python is the goal. Two languages exist only until it can do what JavaScript
does, and JavaScript behaves as before until then.**

- **The definition names its language**, fixed with its version, and a workflow
  has exactly one. A language nobody registered is an error, never a guess:
  instances wait for weeks.
- **`wf.*` is the boundary.** A language brings its vocabulary on top. Policy,
  taint, commit and scenarios know calls by these names and do not change.
- **The diagram stays one format, deriving it belongs to the language.** Editing
  in the diagram, blueprints and mutations are missing for Python at first, and
  the API says so.
- **The host registers Python** (`Options.Languages`). This repository does not
  depend on gpy while JavaScript is here.
- **The version of the interpreter is not stored with an instance**, as it is not
  for goja. A change in gpy that makes a waiting script take another path would
  show as a call that does not fit the record, not as a silent repetition.
- **goja stays in the gate for now.** Scripts of agents are a decision of their own,
  [ADR-0043](0043-agents-write-python-goja-goes.md).
- **The seam is a passage, not a plugin interface.** It stays small and goes with
  JavaScript.

## Consequences

**Buys.** One language in the end, with memory limits and types, that the readers
of a workflow are more likely to know.

**Costs.**
- Everything that reads source is written a second time: check, diagram, live
  state, the assistant's instructions.
- Until the last step there are two of each.
- A run up to the next wait costs about 2.5 ms instead of 1 ms, as the script runs
  in a worker process.

## What would change our mind

- Policy, commit or replay need a special case for Python.
- A scenario of the lead example cannot be expressed.
- Users who maintain workflows prefer the JavaScript version.

## Cost of change

Low until Python workflows can be published. After that, stored definitions
have to be translated.

## Revisions

- 2026-12-25 — Written. Built so far: the seam, and Python in simulations only.
- 2026-12-25 — Python can be published and run (`definitions.language`). Diagram, live state and proposals still refuse it.
- 2026-12-25 — Scripts of agents decided in ADR-0043: Python as well.
- 2026-12-25 — Diagram, live state and coverage for Python: `diagram.Draw` draws from a neutral tree (`diagram.Script`) that the language builds, and a language reports the positions of its calls (`sandbox.SetCallSites`). Editing in the diagram, the Blueprint and proposals are still JavaScript only.
- 2026-12-25 — The assistant can propose in Python (`Authoring.Language`). The language writes its catalog and finds the counter-tests of its scripts; the check of a proposal is the same one. Only the Blueprint and edits in the diagram are still JavaScript only.
- 2026-12-25 — The diagram of a Python workflow also carries what the code compares (`data.condition`) and what it passes to functions (`data.args`): a label is written by the author and can claim something else. JavaScript does not have these.
