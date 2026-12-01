# ADR-0017: Scripts keep data in state, not in a run(args) return

- **Status:** Working
- **Confidence:** Medium
- **Decided:** 2026-10-18
- **Last reviewed:** 2026-12-01
- **Consumers:** the library's public API — every prompt the loop composes, and
  `sandbox.Sandbox.ExecuteTurn`.

## Context

Each turn the model had to implement `function run(args)` and return whatever
it wanted to keep. The convention worked, but it had to be taught: about 3.6 KB
of protocol prompt explained run, return, args and why only the return
survives, on every call. A model writing a script without being told reaches
for something else: plain top-level code, and a variable to keep things in.
The savings from ADR-0005 come from showing the carried value's shape instead
of its values, not from `return` as such. thinking-core's first version had a
persistent `data` global; it was dropped because its values were re-serialised
into the prompt, not because a global is the wrong way to write.

## Decision

A reply is a plain script. The carried value is the global `state`: the
sandbox injects it before the script, reads it back afterwards, and the loop
shows its shape as before. `state.x = …` carries; `state = {…}` does not: the
global is an accessor whose setter throws a TypeError naming the fix, so the
binding cannot be replaced, only its contents changed. A script that declares
a `state` of its own (any `let`/`const`/`var`/function/parameter named
`state`) is refused before it runs. A script that throws carries nothing, so
state stays as it was. Each
script still runs in its own closure, so locals never leak and a top-level
`const` can be declared again. `run(args)`, `args`, `SetRunLeading` and
`RunRequest.InitialArgs` are gone; `RunRequest.InitialState` seeds state.
The protocol prompt is four lines and names only facts about this sandbox.

## Consequences

**Buys.**
- The model writes the way it already would, so there is nothing to learn
  and nothing to forget (no forgotten field in a return, no re-packing).
- A shorter prompt: the protocol went from 3,652 to 514 bytes, and the default
  system prompt from 8,915 to 4,804. On the documents benchmark the same task
  took ~2.7k estimated input tokens instead of ~7.3k.

**Costs.**
- Every consumer's prompts, examples and tests that wrote `function run(args)`
  must be rewritten.
- A model that reassigns `state` pays one turn, the first time: the error says
  to set fields instead. Before, `state = rows` replaced everything kept so
  far without a word, and `let state = …` made the turn keep nothing (see
  [the research note](../research/script-execution-patterns.md)); a loud
  error is cheaper than a silent loss.
- The sandbox warns, in the turn's result, about a Map, Set, function or
  class instance in state (saved as `{}` or dropped), naming the path. State
  is kept either way.
- The long prompt's guards (no tool-call JSON, don't guess names, combine
  steps) are gone from the default. They were measured on weaker models in
  labs/codeloop; nothing yet shows the short prompt holds there.

## What would change our mind

- An eval on a small or local model where the short prompt fails clearly more
  often than the old contract: put back the guard that fixes it, one at a time.
- Models burning turns on the throw (the same error twice in a row, or runs
  that hit the turn cap after reassigning): consider a quieter form, such as
  merging the assigned object into state with a notice.

## Cost of change

Cheap inside the module: the sandbox wrapper and the prompt. Expensive
downstream, because every consumer's scripts and prompts change with it.

## Revisions

- 2026-10-18 — Decided and recorded, replacing the run(args) contract
  described in ADR-0004 and ADR-0005.
- 2026-11-27 — Measured against `main(state)` (the old contract), a shown `data` object and no carry at all ([bench step 1](../bench/01-reliability.md)): on six cheap models the short prompt holds; `state`, `main` and `data` are equally reliable (95%, p ≥ 0.65), `state` is the cheapest, no carry drops to 89%. Data was lost as a local `const` never put into `state` (4 of 600 runs, 6 under `main`); clobbering `state` was not measured.
- 2026-12-01 — `state = {…}` no longer carries: it throws, and declaring a `state` of the script's own is refused before it runs. The research note found both slips silent (clobbering everything kept, or keeping nothing); the cost is one turn the first time a model reassigns. Values JSON cannot keep (Map, Set, functions, class instances) now come with a notice naming the path. The protocol prompt grew by no line: the first bullet states only the fresh scope, and the fields-not-replace and JSON facts moved onto the `state` declaration.
