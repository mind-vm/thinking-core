# ADR-0034: An assistant proposes, the engine checks, a person publishes

- **Status:** Working
- **Confidence:** Medium — built and reviewed (each rule has a counter-test); the mutation operators, the obligation rule and the second-agent split have not met a real tenant's workflows
- **Decided:** 2026-12-14
- **Last reviewed:** 2026-12-14
- **Consumers:** the workflow engine's authoring cases and proposals, the
  `author` and `publisher` roles, the packs `author` and `author.scenarios`,
  `CheckProposal`, the proposal API and CLI
  ([ADR-0025](0025-simulation-is-a-gate-seam-that-fails-closed.md),
  [ADR-0026](0026-simulations-are-jobs-over-in-memory-runs.md),
  [ADR-0027](0027-a-workflow-is-a-program-run-of-the-agent-loop.md),
  [ADR-0029](0029-the-diagram-is-derived-from-the-ast-calls-are-located-by-call-site.md),
  [ADR-0030](0030-signals-are-buffered-per-instance-and-consumed-by-the-wait-at-commit.md),
  [ADR-0031](0031-migrating-a-waiting-instance-rewrites-its-script-after-a-replay-proves-it.md),
  [ADR-0032](0032-a-shadow-run-reads-for-real-only-what-a-pack-declares-side-effect-free.md)).

## Context

An assistant that writes a workflow and the tests for it proves nothing when
both come from the same head: the tests check what the code does, not what the
person wanted. Fachkonzept §17 names the remedies (criteria first, a second
agent for scenarios, coverage as an obligation, counter-tests). The open
question was who enforces them. If the assistant's prompt does, a prompt
change removes the guarantee. If the engine does, the guarantee holds for any
author, including a person's CI bot.

Four facts of the code shape the answer. There is no draft version: a
definition version is live the moment it is inserted, and the definition route
is admin-only. The simulation guard (`simulator`) sits in the API, so an
assistant that calls the engine in-process gets none of it. The draft parser
carries no triggers, so publishing a draft as it is would silently drop the
base version's cron and webhook triggers. And a bare agent name resolves to
the latest version at publish time, so a check against `klassifizieren@1`
could publish against `@2`.

## Decision

- **The assistant calls the engine in-process, as a fixed actor.** Name
  `agent:<id>`, roles `simulator` and `author`, never Admin. It holds no HTTP
  token. An outside author (a CI bot) uses the same engine methods over HTTP
  with a principal holding the same two roles. Every new engine method checks
  the role itself and returns `ErrForbidden`; the API guard is a second layer,
  not the only one.
- **Two roles, and they never meet in one principal.** `author` opens cases,
  writes criteria, submits scenarios and proposes. `publisher` confirms
  criteria, publishes and declines. `CreatePrincipal` refuses `author`
  together with `publisher` or `shadow`: the person who may publish must not
  be the one who writes, and the one who writes must not read customer data.
- **A proposal is a row, not a version.** Cases and proposals get their own
  tables. Publishing goes through the existing definition write, run in the
  publisher's transaction together with the proposal's state change. That
  gives one place that creates versions and no half-live draft.
- **Criteria first, enforced by state.** A case is `criteria`, `confirmed`,
  then `closed`. Checking, simulating, coverage, scenarios and proposing
  refuse a case that is not confirmed. So code before criteria is impossible
  through the engine, whatever the prompt says. Confirmation is bound to a
  hash of the criteria and the interface: the person confirms what they saw,
  and a stale hash is a conflict. The confirmer must not hold `author` and
  must not be the opener. After the freeze criteria can only be added, and each
  addition is marked as added after confirmation.
- **The scenario writer cannot see code.** A second agent, with its own pack,
  gets the intent, the criteria, an interface (input shape, agent names,
  signals, stages, roles, effects) and the gaps as labels. Never code, a code
  hash, a line number or a diff. A definition cannot enable both packs, and the
  engine refuses scenarios submitted by an agent whose definition enables
  `author`. The proposer must differ from every scenario's author.
- **The engine runs the check, and nobody's report is believed.** A proposal
  is checked by a pure function over the draft, the pinned agents, the policy
  snapshot and the stored scenarios, as a job on the simulation queue. A report
  the assistant brings is never stored or shown. The order is fixed:
  1. **Baseline.** Every scenario runs once. A failing one blocks, and then no
     counter-test runs, because a mutant killed by an already failing scenario
     says nothing.
  2. **Criteria.** Each criterion needs a passing scenario that lists it. A
     scenario without `expect` counts for nothing, so it is refused at
     submission and, if one is present anyway, blocks the check. An empty
     criteria list blocks too: nothing was asked for, so nothing was proved.
  3. **Obligations.** Every stage must be reached and every arm of every
     branch, approval and switch (default included) must be taken. `idle` means
     "the runs do not say" and counts as uncovered; only `done` is covered.
     Otherwise "unknown" would be reported as "proved".
  4. **Counter-tests.** The code is changed on purpose and a scenario must
     notice. Four operators: negate a `when`, shift a boundary (`>` with
     `>=`, `<` with `<=`) in a condition, turn an `approve(...)` into `true`,
     and drop a call to an effect. A mutant is built from the parser's AST and
     must pass the definition check again, or it is `invalid`. An invalid
     mutant is listed as a notice and never blocks. A survivor blocks, and its
     message says what the scenarios missed, never the code.
  5. **Outcome.** `ready` or `blocked`. A deadline leads to `blocked` with the
     reason.
- **A parent cancel and a dead check are errors, never `ready`.** If the run
  was cancelled by its parent the check ends in an error. If every generated
  counter-test is invalid, the check blocks: a check that tested nothing must
  not pass as one that tested everything.
- **There is no override.** The way out of a survivor is a scenario, which a
  person with `author` (not the proposer) may submit as well. If an override
  is ever needed, it is a later ADR with its own audit trail.
- **Publishing closes the silent drifts.** In one transaction: lock the
  proposal, require `ready`, take the definition's lock and require that no
  version was published since the base (else the proposal becomes `stale` and
  the answer is a conflict), copy the base's triggers and watch count into the
  new version, and use the agent pins fixed at propose time as `name@version`.
  The publisher must not be the proposer.
- **The review is computed, not stored.** What a person reads is built on
  read: the case, who confirmed what, the scenarios as stories, a line diff of
  the code, the definition fields that changed, what the proposal *widens*
  (packs, irreversible permissions, limits), the diagram with the changes
  against the base, coverage, obligations and counter-tests.
- **No hardening in 2.6.** Fachkonzept §16 step 5 (model probe, replay) is not
  part of this phase. Without an API key the scenarios are scripted only. A
  replay tool may follow 2.2b and the model probe 2.2a.
- **No core change.** Everything lives in the workflow module. Release
  `workflow/v0.9.0`, together with 2.2b (main already carried the authoring groundwork, so a 2.2b-only tag would have shipped half of it).

## What it cannot do

- **Know that a scenario asserts the right thing.** The check proves that the
  scenarios notice these four kinds of change and reach every arm. It does
  not prove that the criteria say what the person meant. That is what the
  confirmation by a person is for.
- **Catch every equivalent change.** An operator can produce a mutant that
  behaves the same as the original, and that survivor blocks. The operators
  are chosen so that one boundary or arm scenario separates them, the list is
  capped and visible, and a person can add a scenario. There is no override.
- **Mutate inside `all()` and `race()`.** An `approve(...)` inside such a
  thunk cannot be turned into `true`, because a waiting call there is not
  allowed in that form. Those mutants are `invalid` and listed. The approval
  arm is still an obligation, so the gap shows up as an uncovered arm rather
  than as a silent pass, but the counter-test for it does not run.
- **Replace the person.** A publisher still has to read the review. The engine
  makes the review honest; it does not make it unnecessary.

## Consequences

- A migration adds the case and proposal tables (0026; 0025 belongs to 2.2b).
  A new prompt (the two packs) gets its own golden. The engine's and the
  core's prompt goldens do not move, because authoring is opt-in
  (`Options.Authoring`, nil by default).
- Removing the refusal scenario from the shipped example (Rechnungsfreigabe)
  leaves the rejected arm uncovered, and that blocks. It does *not* leave the
  `approve`-to-`true` mutant alive: another scenario kills it. An earlier note
  of the plan said both; the obligation is what catches the missing refusal,
  the mutant is not.
- Anything that wants to publish "from the assistant" has to be a person with
  `publisher`. The facade the assistant holds has no publish, confirm or shadow
  method, and a test pins that.
- A shadow run's data stays out of the assistant's reach: it holds `simulator`,
  the engine filters shadow and replay reports from that role, and `author`
  cannot be combined with `shadow`.

## What would change our mind

- Equivalent mutants blocking real workflows often enough that people ask for
  an override. That needs the audit trail first.
- Scenario writers that only restate the criteria's wording and miss real
  boundaries. Then the interface given to them is too thin, or the criteria
  need a stricter form.
- Teams that want proposals as versions (for example to migrate to a draft).
  That is a change to ADR-0031's model, not to this one.

## Revisions

- 2026-12-14 — Written before the build (Phase 2.6 PR0), and revised with the
  decisions of PR1 (#137): a parent cancel is an error, a scenario without
  `expect` counts for nothing, an empty criteria list and a check whose
  counter-tests are all invalid block, invalid counter-tests are listed as
  notices, and approvals inside `all()`/`race()` thunks cannot be mutated.
  Status moves to Working when the build ships.
- 2026-12-14 — Built (Phase 2.6 PR1 to PR7: #137 check, #140 cases and roles,
  #142 proposals and publish, #144 API and CLI, #145 packs, #148 example).
  Status moves to Working, Confidence to Medium. Review changed the plan in
  these places: names starting `authoring.` are reserved and the confirmation
  comes from the engine, never from a signal a script could send; an
  `Idempotency-Key` is bound to the request's kind and body (migration 0027)
  and keys starting `agent:` are reserved; the check fails a proposal that
  outlives the job timeout instead of staying `checking`; criteria added after
  the check block publishing; reach widened through a pinned agent's packs is
  shown; a closed case cannot be published; a changed policy is shown. A
  principal holding `author` is also refused `replay` (it reads production
  data, like `shadow`). The Vorlage no longer reports an unchanged pricing as
  a change.
- 2026-12-14 — The MCP face of the same separation is
  [ADR-0035](0035-the-engine-is-reachable-as-an-mcp-server-publishing-is-not-a-tool.md)
  (Phase 2.7): the tool list has no publish, confirm or decline, and the
  scenario writer's tier cannot be combined with one that shows code.

- 2026-12-14 — Phase 2.8 ([ADR-0036](0036-a-model-probe-runs-a-scenario-n-times-on-the-real-model-against-its-own-budget.md)),
  decided before the build. The "Härtung" step that was deferred in 2.6 comes
  as information, not as a tool: the assistant gets no probe tool, because a
  probe costs money and the agents it pins are not its own text. The proposal
  view shows each pinned agent version's latest finished probe, or none, and
  the publisher decides. The proposal check stays deterministic and refuses
  probe scenarios.

- 2026-12-15 — Phase 2.9 ([ADR-0037](0037-a-diagram-edit-is-a-typed-source-change-that-enters-the-authoring-loop-as-a-case-of-its-own.md)),
  decided before the build. A case can now begin from a diagram edit
  (`origin = diagram`) and carries the criteria, interface and scenarios of
  the case that published its base; the confirmation is not carried. Carried
  scenarios may be withdrawn by an author, only before confirmation, and the
  criteria hash then covers the remaining carried names. The rules here do not
  change: an author never publishes, and the publisher is not the proposer, so
  a diagram edit needs two people.
