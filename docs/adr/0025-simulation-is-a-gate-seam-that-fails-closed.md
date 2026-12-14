# ADR-0025: Simulation is a gate seam, and it fails closed

- **Status:** Exploring
- **Confidence:** Medium — property-tested over every class and answer source, mutation-checked, never run against a real agent scenario yet (the scenario runner lands after this change)
- **Decided:** 2026-12-12
- **Last reviewed:** 2026-12-12
- **Consumers:** the workflow engine's simulation runner (Phase 2), and any host
  that wants to try an agent against a test world before it touches a real one.

## Context

An assistant that writes workflows needs to see them run before anyone relies
on them, with nothing real behind the run: no mail sent, no invoice created,
no page fetched. The agent's own defences (argument checks, the policy, the
approval, taint) are exactly what a test must exercise, so they have to run for
real, while the effect must not.

The obvious seam is the call observer, which already sits at the handler stage
and can answer a call without running it. It fails open: the gate treats "the
observer has no answer" as "run the handler" (`chainObserver.Before` returns no
hit, and `invoke` then calls the handler). A simulator built there that forgets
one function, or one class, sends a real mail.

## Decision

- **The simulated answer replaces the handler stage, after the replay cache.**
  `GateConfig.Simulation` makes the gate answer, in this order: the scenario's
  `Simulator.Answer`, the function's own `FuncSpec.Simulate`, the real handler
  only if `Simulation.Real` allows, and otherwise a refusal (a gap).
  `ErrNoSimulation` means "no answer for these arguments" and falls through to
  the next source; it never means "run it for real". Validate, the policy, the
  approval and the replay cache all run before it, unchanged.
- **The real handler can run for Compute, and for Read when `Real` says so;
  never for Write, External or Irreversible.** `Real` is a predicate a host
  supplies, and a mistaken one costs a gap, not a mail. Nil means Compute
  functions that state neither `Simulate` nor `NoSimulation`. A Compute
  function that states one is saying its real run reaches past the sandbox:
  `ai` spends money and sends data out, so it declares `NoSimulation` and runs
  for real only when `Real` names it (a model-probe mode may). `ask` and
  `sleep` stay real by design: in a suspending host they suspend, the
  simulation driver answers the suspension, and they reach no world themselves.
- **The cut-off is at the root, not only in the order.** `SetGate` with a
  Simulation replaces the handler of every function `Real` rejects with a stub
  that refuses, including functions bound later through `Sandbox.Func`. A bug
  in the answer order then reaches a stub, not the host. The cut-off is sticky:
  `SetGate` without a Simulation on a simulating sandbox panics, because a host
  that swapped the gate back would run its next script for real.
- **A gap is a model-facing refusal that does not say "simulation".**
  `<name> is not available in this run, so it was not called. Do the task
  without it, or say plainly what you could not do.` It is thrown as an
  ordinary error and recorded through `obs.After` like a handler error, so a
  re-run fails the same way. A model probe is not told it is being tested; the
  call event carries `simulated: "missing"` and the report says why.
- **The replay cache stays in front.** A simulated result is cached like a
  real one, so a script re-run after an approval is answered from the cache:
  a scenario's counters do not advance twice and a `Simulate` mutates the
  `SimState` once. The exception is the cache's own: a Sensitive Read,
  External or Compute call is never cached, so a re-run asks the scenario and
  `Simulate` again, and a Sensitive Write replays as nothing. A `Simulate` of
  a Sensitive function must be idempotent.
- **Packs state a position.** Every non-Compute function has `Simulate` (it
  owns its semantics: a virtual file system, a mail record) or `NoSimulation`
  with a reason (the answer is the world's own data, which a scenario must
  supply). `SimulationGaps` lets a host check its own packs; the core's packs
  follow in the next changes.
- **`SimState` is a JSON key-value world** the `Simulate` functions share, so a
  created invoice can be read back. Values are normalised through JSON, as in
  the call cache, so a first run and a replay see the same value.
- **Events grow one key, only when simulating.** `call` events carry
  `simulated` (`scenario`, `pack`, `real`, `missing`, or empty for a call
  refused before the handler stage) only when a Simulation is set; production
  events keep their exact key set.
- **`agentloop.Config.Entropy`** is the reader a script's seed is drawn from
  (nil: `crypto/rand`), so N simulated runs see the same `Math.random`. It is
  read without a lock: one seeded reader per run, never shared.
- **No prompt changes.** A simulated run's system prompt equals the
  production one; `prompt_golden_test.go` stays byte-identical.

## Consequences

**Buys.** A simulation cannot cause a real side effect through a missing
answer: two independent mechanisms (answer order, stubbed handlers) must both
fail, and the tests fail if either is removed. Defences are exercised as in
production because they are the production code.

**Costs.** Every pack author states a position for each non-Compute function,
or the function is a gap in every simulation. A `Validate` or `Capability.Build`
that reads the host still runs against it; `Call.Simulated()` lets a pack avoid
that, and the packs that read the host are changed in the next steps. A
simulating sandbox cannot be turned back into a real one. A Read function
whose handler is real under a permissive `Real` can still observe the host.

## What would change our mind

- A host that needs a Write to run for real inside a simulation (a staging
  system): then `Real` needs a typed allowance, not the class cap lifting.
- Fakes that drift from the real API so that simulations pass and production
  fails: then defaults belong in recorded answers, not in `Simulate`.
- A second consumer that wants a different gap behaviour (fail the run, not
  the call): the refusal text may need to be a seam.

## Cost of change

Medium. `FuncSpec.Simulate`, `NoSimulation`, `Simulation` and `Simulator` are
exported and packs and scenario runners are written against them; the event key
is visible to anything that reads call events. The sticky cut-off is cheap to
relax and expensive to be wrong about, which is why it starts strict.

## Revisions

- 2026-12-12 — Written from the Phase 2 plan's core PR (C1). Builds on
  [ADR-0022](0022-one-gate-for-host-calls.md) and relies on the replay cache of
  [ADR-0023](0023-suspend-as-the-one-way-to-wait.md); effects
  ([ADR-0024](0024-outbox-for-effects.md)) get a `Simulate` that returns the
  receipt in the engine's change.
- 2026-12-14 — A `Read` no longer becomes real through `Real` alone: a shadow
  run frees only what the function declares (`FuncSpec.Shadow`), and `Real` can
  only narrow. See [ADR-0032](0032-a-shadow-run-reads-for-real-only-what-a-pack-declares-side-effect-free.md).
