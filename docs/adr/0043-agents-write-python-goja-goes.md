# ADR-0043: Agents write Python too, and goja goes

- **Status:** Exploring
- **Confidence:** Medium — Python runs on the real loop and solved the same data tasks; a coding agent has not been tried with it
- **Decided:** 2026-12-25
- **Last reviewed:** 2026-12-25
- **Consumers:** assistants in SaaS applications; codeit; the Python adapter of `mind-vm/gpy`

## Context

[ADR-0042](0042-workflows-move-to-python.md) moves workflows to Python and left
the scripts of agents open. Two things settle them now:

- **The core should not rest on somebody else's engine.** We keep a fork of goja
  with limits of our own ([ADR-0007](0007-goja-synchronous-runtime.md)). It has to follow the original
  for good and stays a compromise.
- **Specialists read and change the scripts and flows**, not web developers.

An own JavaScript engine was planned and measured the same day, then dropped:
it only pays if web developers write the scripts.

## Decision

**Python is the one language of thinking-core, for agents as for workflows. gpy
is the engine. JavaScript stays the default until Python can take its place, then
it is removed together with goja.**

- **What a mistake does weighs most.** A missing field is a `KeyError` in Python;
  in JavaScript it is `undefined`, which a calculation carries on to a wrong
  answer. An assistant works on invoices and deadlines, where a loud error
  costs a turn and a silent one costs the customer.
- **`Decimal` and `datetime`** are part of the language's library.
- **One language for every task.** Splitting by task, JSON here and code there,
  fails on the first run that does both, and costs two engines, prompts and
  checks for good.

In this order, each a change of its own:

1. codeit can run in Python, and is compared with JavaScript on whole tasks.
2. Every pack describes itself in Python, not by hand in the adapter.
3. The gate, the call cache and the packs do without goja's types.
4. Python becomes the default.
5. JavaScript and goja are removed, in a release marked as breaking.

## Consequences

**Buys.** One engine, which is ours, with limits on memory and steps. One syntax
tree for checks and the flow editor.

**Costs.**
- Models expect `pandas` and `requests`, which do not exist here. The check has to
  say so, with what to use instead.
- JSON is a little clumsier: `row["address"]["city"]`, `None` for `null`.
- Prompts tuned on JavaScript over many runs start again.
- The fork has to be kept current until step 5.

## What would change our mind

- codeit solves clearly fewer tasks in Python (step 1).
- Those who maintain scripts turn out to be web developers.

## Cost of change

Low until step 3. After it goja's types are gone from the public interface, and
hosts have changed their code.

## Revisions

- 2026-12-25 — Written.
