# ADR-0029: The diagram is derived from the AST; calls are located by call site

- **Status:** Working
- **Confidence:** Medium — the generator is fuzzed against CheckWorkflow, its positions are checked byte for byte against goja at runtime, and the lead example's calls land on the expected nodes in all eight scenarios and in the engine; live state still guesses arms that contain no call, and nothing has run under production load
- **Decided:** 2026-12-12
- **Last reviewed:** 2026-12-13
- **Consumers:** the customer-facing workflow diagram, the live and snapshot
  status of an instance, and simulation coverage
  ([ADR-0027](0027-a-workflow-is-a-program-run-of-the-agent-loop.md),
  [ADR-0028](0028-children-are-agents-a-parent-waits-on-an-event-suspension.md)).

## Context

A workflow is code (ADR-0027), and the customer sees it as a diagram
(`docs/workflow/fachkonzept-phase-2.md` §20). The contract of §20 is that the
diagram is generated, never drawn, so it cannot disagree with the code. It must
also carry status: where a running instance is, and which parts a set of
simulations reached. Both need a way from "this call just happened at runtime"
to "that node in the picture".

The obvious key, the ordinal of the call (`Call.Index`), does not work. It
counts executions, so a loop, a branch taken or not, or a helper function
shifts it, and the same node gets different numbers in different runs.

## Decision

- **The diagram is generated from the goja AST** of the stored workflow code.
  The generator refuses any script that `CheckWorkflow` refuses. Nothing is
  stored and nothing is drawn by hand.
- **The output is a FlowJSON envelope:** `{meta: {workflow, version, code_hash,
  diagram_version, warnings?}, diagram: {version: 1, nodes, edges}}`. The
  envelope exists because Flowit's schema forbids extra root fields. The
  engine has its own small types with the same field names and a test against
  a copy of the schema; it does not import Flowit (public, MIT; see Revisions).
  Mermaid is a second rendering of the same graph.
- **Node IDs come from structure:** `<stage>/<kind>:<name or ordinal>`. The
  stage name is written as in the code (Unicode); only `/`, `:`, `%` and `#` (and
  control characters) are percent-escaped, so the `#2` suffix cannot be forged
  by a label. Before the first `stage()` the stage segment is empty
  (`/agent:klassifizieren`). A repeat within a stage gets `#2`, `#3`. Edge IDs
  are `<source>#<sourceHandle>-><target>`.
- **Handles are fixed:** `in`/`out`; `when:<label>` and `else` on a branch;
  `approved` and `rejected` on an approval; `error` (label "bei Fehler")
  from every observable node inside a `try` with a non-empty `catch` to the
  catch entry. Positions are `{0,0}`; the engine
  gives only layout hints (`rank`, `order`) and Flowit places the nodes.
- **A runtime call is located by its call site, not its ordinal.** The core
  reports `Call.Sites`: the (line, column) of the open call in each script
  frame, innermost first, relative to the code given to `ExecuteTurnContext`.
  The generator keeps the position of each anchor call (`agent`, `approve`,
  `stage`, `all`, `race`, `sleep`, `continueAsNew`, a pack or effect call), the
  ranges of function bodies that are not thunks (opaque), and the ranges of
  code nodes. `Locate(sites)` walks innermost to outermost: an anchor gives a
  node, an opaque range defers to the next site, a code range gives its code
  node, anything else is counted as unmapped.
- **The workflow library runs under a name** (`workflow:lib`), so its frames
  drop out of `Sites`. The workflow module subtracts the prefix line it adds.
- **`when()` stays ungated.** Gating it would shift the `Index` of every call
  after it in running instances and in the `CallCache`. The branch a run took
  is inferred instead by replaying the path: the shortest path through nodes
  that make no observable call (branch, end, code without a pack call, fork)
  between two visited nodes. Nodes and edges on it are done; the untaken arms
  of a branch on the path are `skipped`, unless visited.
- **Coverage uses `skipped` for "never reached", not `idle`,** because in Flowit
  `idle` removes a status and would show nothing. Reached nodes are `done` with
  a badge such as `3×`.
- **Labels are German,** all in one file, because the reader is the customer.
- **No default prompt changes, and nothing new is gated.** The sites are
  additive and appear only in events and reports.

## Consequences

**Buys.** A diagram that cannot drift from the code. One mechanism serves live
status, snapshot and coverage. No new gated call, so the call sequence of
running instances is untouched.

**Costs and limitations.**

- If the path between two visited nodes is ambiguous, the nodes stay `idle`
  rather than guessing. The same holds for an end node when more than one end is
  reachable without an observable call.
- JS pack modules and `require` also run as `""`, so their frames look like
  script frames. They are left alone: naming them would change error text the
  model sees.
- IDs change when the code changes. Every instance therefore carries the
  `code_hash` of its version, and a live view shows that version's diagram,
  never the newest.
- A call nested inside another expression collapses into the enclosing code
  node and adds a warning to `meta`.
- Columns are goja's; an `autoReturn` on the last line can shift them.

## Deferred

- Comparing two versions of a diagram (§20.3.3).
- Editing the workflow in the diagram (§20.6).
- Stored layout positions.
- A requirement that loop conditions use `when`.
- Wishes on the Flowit side (a waiting status, group nodes, a coverage view).

## What would change our mind

- A construct whose branch cannot be inferred from the path and matters to a
  customer: `when()` would have to be gated, with a migration for running
  instances.
- Call sites that prove unreliable across goja versions.

## Cost of change

Low until the first release, then Medium: the envelope, IDs and handles are a
contract with the UI, and `diagram_version` is the only lever.

## Revisions

- 2026-12-12 — Written before the implementation (Phase 2.3a, PR0).
- 2026-12-13 — Implemented (PR #101 to #108). Changes from the plan: a `try`
  with a real catch gets `error` edges from every step in its body; pack calls
  are found by free identifier (no capability is built); exactly-once call
  accounts live in `call_accounts`; events carry `run_id`; simulations record
  what each `when()` returned, so coverage observes branches instead of
  guessing them (the engine's live state still guesses arms without calls).
- 2026-12-13 — Phase 2.4 PR11: a live instance records what each `when()`
  returned too. The commit writes one `branch` event per place and outcome
  (`branch_accounts`, exactly-once like `call_accounts`, in the same
  transaction as the calls and on the same terminal path), and the fold reads
  them before it guesses: a route may not cross an arm no `when()` was seen to
  take, and an observed arm is marked taken. No visit count is kept; badges
  still come from calls. A feed written before the event existed is still read
  by guessing.

- 2026-12-15 — Phase 2.9 ([ADR-0037](0037-a-diagram-edit-is-a-typed-source-change-that-enters-the-authoring-loop-as-a-case-of-its-own.md)),
  decided before the build. Nodes gain `data.edits` (the typed changes the
  diagram offers, or why one is blocked) and `Changes` gains `edited`, because
  a threshold behind a label without a number changes the script and not the
  ids. Node ids are unchanged and `DiagramVersion` stays 1.
- 2026-12-15 — Phase 3 ([ADR-0038](0038-the-blueprint-is-a-second-projection-of-the-ast-exec-is-the-diagram-data-wires-are-only-what-the-ast-proves.md),
  [ADR-0039](0039-the-engine-serves-its-own-editor-same-origin-token-in-session-storage.md)).
  Correction: Flowit is public (MIT), so "whose repository is private" no
  longer holds; the engine still has no Go dependency on it, now for the
  release cadence and not for privacy. The FlowJSON envelope and its ids are
  unchanged; the Blueprint view (data wires, pins) is a second projection next
  to it, and the browser editor is served by the engine.
