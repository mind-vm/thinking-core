# ADR-0036: A model probe runs a scenario N times on the real model, against its own budget

- **Status:** Working
- **Confidence:** Medium — built and run live: a probe on a real model, offline and on the server, met and missed as designed; the threshold and the verdict names have met two real definitions, not yet a customer's
- **Decided:** 2026-12-14
- **Last reviewed:** 2026-12-14
- **Consumers:** the scenario format and report, `Simulate` and the
  simulation worker, the shadow meter and its ledger, `StartSimulation`, the
  proposal `Review`, `workflow simulate`, and the loop capability that builds
  the `ai` pack
  ([ADR-0025](0025-simulation-is-a-gate-seam-that-fails-closed.md),
  [ADR-0026](0026-simulations-are-jobs-over-in-memory-runs.md),
  [ADR-0032](0032-a-shadow-run-reads-for-real-only-what-a-pack-declares-side-effect-free.md),
  [ADR-0033](0033-a-replay-answers-a-new-version-from-an-ended-instances-record-and-reports-where-it-leaves-it.md),
  [ADR-0034](0034-an-assistant-proposes-and-the-engine-checks-a-person-publishes.md),
  [ADR-0035](0035-the-engine-is-reachable-as-an-mcp-server-publishing-is-not-a-tool.md)).

## Context

A scripted scenario answers "does the code around the model behave?". It
cannot answer "does the model still do the right thing after a prompt or model
change?", because the model's answers are written into the file. The only
real-model runs today are shadow runs, and those need production data, a role,
and a recorded input.

A model's answers vary. One run proves little, so the honest result is a
frequency ("19 of 20"), and a CI job needs a threshold to turn that into a
yes or no. The danger is the cost of getting this wrong in two ways. A probe
spends money, so a path that spends by accident is worse than a missing
feature. And a probe that tells the model it is being tested, or sends it a
different prompt than production does, measures something that never runs.

## Decision

- **The threshold lives in the scenario file.** `model: real` plus
  `probe: {runs, pass}`, for example `runs: 20, pass: 19`. The file is the
  single source, so CI decides by what was reviewed, not by a flag someone can
  lower. A request or CLI `--runs` that differs is refused. `model: real`
  without `probe` stays refused outside shadow, now with a message that names
  the missing block. Runs are capped (`MaxProbeRuns`) so one file cannot be an
  open-ended bill.
- **Nothing spends by accident.** `Simulate` refuses `model: real` unless the
  caller passes an explicit `Probe` input holding a client and a cost cap, and
  it never uses `Options.LLM` for one. The authoring facade and the proposal
  check call `Simulate` with the worker's options, and those carry a client. If
  `model: real` could reach it, the assistant would spend the tenant's money.
  A test pins that it cannot.
- **The roles are the engine's, not the API's.** A server-side probe needs
  Admin or `simulator`, and an actor whose name starts with `agent:` is
  refused. The simulator guard otherwise sits only in the API and in the MCP
  guard table (ADR-0035), and a probe is the first simulation that costs
  money. MCP `start_simulation` and the proposal path refuse probe scenarios,
  and the proposal check stays deterministic.
- **A separate monthly budget on one ledger.** Probes get
  `probe_budget_micros_month`, NULL meaning refused, as for shadow. The
  ledger `simulation_usage` gains a `kind` (shadow or probe) in its key. Two
  budgets, because a CI loop of probes must not use up the shadow budget kept
  for checks before go-live, and the two have different owners. One ledger,
  because the metering, the period and the cleanup are the same. Changing the
  key means the shadow upsert's conflict target changes in the same change, or
  spend goes unrecorded without an error anyone sees. The definition must have
  pricing, because the meter counts the definition's rates and nothing else.
- **A probe has three outcomes, not two.** `met` and `missed` are about the
  model. `incomplete` means a run ended in error (budget, provider) and the
  threshold was not met, so the result says nothing about the model. CI must
  tell "the prompt got worse" from "we ran out of money", and a single failure
  exit code would hide the second. The report also counts how often each
  expectation failed, because a 17 of 20 that always misses the same check is
  a different finding from one that misses at random.
- **Without `--probe`, the CLI lists probes and does not run them.** An
  offline `simulate` stays scripted and free, and the exit code ignores the
  skipped files. The cost is that a forgotten CI job hides a regression, so
  the line names the count.
- **The review shows probes; it does not gate on them.** The proposal view
  lists the latest finished probe of each pinned agent version, or none. The
  assistant gets no probe tool: a workflow does not judge (it has no `ai`), the
  agents it pins are not its own text, and every probe costs money. A publisher
  who sees "none" or "missed" decides. A probe is a frequency measured on one
  day against a provider that changes, so it is information, not proof.
- **A probe sends what production sends.** A test compares the probe's
  recorded requests with the engine's prompt golden for the same definition
  and input. The gap message already avoids the word "simulation" so the model
  does not learn it is tested. A probe frees only Compute, never a Read or an
  External: the world stays simulated.
- **`ai` is freed by who built it, not by its name.** Shadow runs (and now
  probes) used to free `ai` and `aiJSON` by function name. A host that
  replaces the capability under that name, or provides a function called `ai`
  from another capability, would be freed to an unmetered backend. The loop
  now records that the engine's own `ai` pack was built, and only then are
  the names freed. The sandbox panics on a duplicate name, so the names are
  then the engine's. For other hosts the call is simulated and the scenario
  must answer it. This is a behaviour change for hosts that override `ai`.
- **Replaying agent runs against a model is closed as covered.** A shadow run
  already runs real inputs on the real model, and a probe measures
  frequencies. A replay of an agent's record diverges at the first different
  call (ADR-0033), so it would measure the divergence, not the model.

## What it cannot do

- **Prove anything.** A met verdict is a count on one day. Model drift at the
  provider makes yesterday's result weak evidence for tomorrow. Safety stays
  with the deterministic layers: policy, approvals, taint, the code check and
  the outbox.
- **Match the provider's bill.** The meter counts the definition's pricing.
  A gateway that marks up, or concurrent runs in flight past the cap, make
  the real spend higher. The pricing should be the provider's actual rate.
- **Probe another model than the definition's.** To probe a candidate, probe a
  draft definition.
- **Test a function the scenario does not answer.** A gap reaches the model as
  "not available", which production would not say. Scenarios should answer
  every function the agent uses, and the report lists gaps.
- **Measure a workflow's own logic.** A workflow has no `ai`, so a workflow
  probe measures its children's models only. One whose children are all stubbed
  or scripted asks no model and is refused.

## Consequences

- Migration 0029 adds the probe budget, the ledger's kind and key, and the
  stored threshold. Existing ledger rows become kind shadow.
- `ReportVersion` stays 1: the report gains an optional block, and old
  reports and goldens do not move.
- Live tests sit behind a build tag, so the ordinary test run neither compiles
  nor skips them.
- Core is unchanged. The `ai` rule lives in the workflow module's loop
  wiring.

## What would change our mind

- A need to probe in the proposal check. That would need a budget the
  assistant cannot exhaust and a decision on whether a flaky check may block a
  proposal. Today it stays deterministic.
- Verdicts that CI cannot act on: a team that wants a confidence interval, or
  a threshold per expectation, would revise the format.
- A shared budget turning out simpler for operators than two. The ledger's
  kind makes merging them a configuration change.
- A real replay of agent runs on a model, if shadow runs prove too coupled to
  production data.

## Revisions

- 2026-12-14 — Written before the build (Phase 2.8 PR0). Status moves to
  Working when the build ships and the live verify runs have happened.
- 2026-12-14 — A server-side probe of a draft needs the tenant token, because a draft sets its own pricing and the probe budget is counted in that pricing; the `simulator` role may probe only published versions, and every child is already a published, pinned agent.
- 2026-12-14 — Built (PR #159 to #163) and verified live. Offline, `claude-haiku-5.5` met 20 of 20 for 0.0038 USD and `gpt-4o-mini` missed with 15 of 20 for 0.0067 USD (truncated company names from a model-written regex). On the server, `devstral-small` met 5 of 5 with 520 micros in the ledger; `gpt-4o-mini` was refused by the EU endpoint, so its runs ended in error and spent nothing. Status moves to Working, Confidence to Medium.
