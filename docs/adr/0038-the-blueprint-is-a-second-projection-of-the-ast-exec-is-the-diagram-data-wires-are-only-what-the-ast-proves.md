# ADR-0038: The Blueprint is a second projection of the AST; exec is the diagram, data wires are only what the AST proves

- **Status:** Working
- **Confidence:** Medium — built (data-flow analysis, Blueprint projection, engine, HTTP, CLI, MCP) and used in the browser editor and its tests; not yet run by a customer
- **Decided:** 2026-12-15
- **Last reviewed:** 2026-12-19
- **Consumers:** a new `diagram.BlueprintOf` and its HTTP, engine and CLI
  surfaces (`?format=blueprint`), the browser editor of
  [ADR-0039](0039-the-engine-serves-its-own-editor-same-origin-token-in-session-storage.md),
  and Flowit's `blueprint` plugin
  ([ADR-0029](0029-the-diagram-is-derived-from-the-ast-calls-are-located-by-call-site.md),
  [ADR-0037](0037-a-diagram-edit-is-a-typed-source-change-that-enters-the-authoring-loop-as-a-case-of-its-own.md)).

## Context

Customers want to read a workflow like an Unreal Engine Blueprint: exec wires
for the order, a `if` with a condition input and True/False outputs, data wires
for where a value comes from, and the editable values (limit, deadline) as a
field in the node. A throwaway prototype showed that this reads well, and it
derived the data wires and conditions from the source text with regular
expressions. That is the drawing ADR-0029 rules out: a wire the code does not
have is a claim a customer signs off on.

The existing diagram cannot simply grow data nodes. `diagram.Apply` proves
after every edit that the old nodes survive and only the announced ones are
new; `Compare`, `Locate`, coverage and the live state replay paths over nodes,
and a data node is a node with no observable call. See the Fachkonzept
Phase 3, decision D1.

## Decision

- **A second format next to FlowJSON.** `GET /v1/workflows/{id}/diagram` and the
  case diagram accept `format=blueprint`, with the envelope
  `{meta, blueprint}`. `meta` gains `blueprint_version` (pins, data node ids,
  field bindings); `diagram_version` stays 1 and keeps meaning the ids and
  handles. `Graph`, `Generate` and the existing envelope golden do not change.
- **The exec half is the diagram, id for id.** Every FlowJSON node and edge
  appears with the same id, source, target and handle names as pin ids
  (`stage` stays, as a compact node). A test over the corpus and the fuzz
  inputs makes this an invariant, so live state, the event stream, coverage and
  `data.edits` need no translation.
- **Blueprint-only nodes have ids that start with `#`**, data edges with `d:`.
  `escapeID` encodes `#` in every name part and every FlowJSON id has the shape
  `<stage>/<kind>:…`, so a collision is impossible, even through a label.
- **A data wire exists only where the AST proves it.** A name is a producer when
  it is bound exactly once in the whole script, by `const`, to an anchor call
  (the rule of "one name, one binding" that `editScan` already uses for
  thresholds). `let`, a second binding, spread and computed keys give no wire,
  but a node "Variable" or "Ausdruck" with the source text. A missing wire is
  visible and honest; a wrong one is a claim.
- **A closed list of pure nodes.** Comparison, not, and/or, default (`??`),
  duration (`ms`) and a literal constant; everything else is one "Ausdruck"
  node with the clipped source. Arithmetic, template strings and helper calls
  stay text.
- **Inline fields come from `data.edits`.** The engine writes, per field, the
  binding to the typed change, the initial value and, for a blocked edit,
  `readonly` and the reason. The UI never guesses which field is which edit,
  and a new edit kind appears without UI code.
- **Pin types read the pinned agent's `output_schema`.** They never enforce one
  and no prompt changes; open question 2 of the Fachkonzept Phase 2 stays open.
- **No Go dependency on Flowit**, though it is public (MIT). The types are
  small, and a dependency would tie the workflow release to Flowit's cadence.
  The schema copy follows Flowit's release.

## What it cannot do

- **Show a data flow the AST does not prove.** Helper functions, loop
  variables, reassigned names and the workflow library are opaque; the view
  says so with a warning instead of drawing a guess.
- **Edit structure.** A wire cannot be dragged and a node cannot be added; the
  only edits are the three of ADR-0037.
- **Be stable for a consumer that stores pin ids across versions.** It is
  stable within one `blueprint_version`, no longer. Within one version, pin
  ids, data ids and `data.bind` do not change; new node types may be added
  (the frames of 2026-12-20 were), so a reader checks `type` and reads only
  `"blueprint"` nodes as blueprint nodes.

## Consequences

**Buys.** The Blueprint view with exact wires, and the existing diagram, its
proof, coverage and live state untouched; one invariant instead of a new
mapping.

**Costs.** Two projections of one AST to keep in step, and a second parse for
the data flow analysis. The pin and `#` ids become a contract with
`blueprint_version` 1 once released. Pins for agents without a schema are
coarse.

## What would change our mind

- A second consumer of data nodes inside the main graph (for example a coverage
  that wants data), which would argue for one graph.
- Customers asking for wires through helper functions often enough that "opaque"
  is the wrong default.
- Flowit dropping `blueprint` pins or changing the FlowJSON shape the view
  relies on.

## Cost of change

Low before the first release. After it the pin ids, `#` ids and
`blueprint_version` are a contract with every consumer; the exec half is
already one with `diagram_version`.

## Revisions

- 2026-12-15 — Written before the build (Phase 3.0, PR0), with the Fachkonzept
  [Phase 3](../workflow/fachkonzept-phase-3.md). Status is Exploring (the
  vocabulary has no "Proposed"; this record is a proposal until the build
  ships). It moves to Working when the view is built and run live.
- 2026-12-19 — Built and released with `workflow/v0.14.0` (Phase 3.1 to 3.6,
  #178, #179, #182, #184). Status Working, confidence Medium. What changed
  during the build: a value the script writes, directly or through an alias,
  loses its wire (the review of #178 needed four rounds for that); a deadline
  through a constant becomes a node `#const:NAME` with its own field; frames
  (`parentId`) are still missing until Flowit FL-95.
- 2026-12-20 — Frames (Flowit FL-95, released in 0.7.0). Each stage is a
  node `{id: "<stage>/frame", type: "comment", position: {0,0}, data: {title,
  color}, zIndex: -1}`, all of them before every other node (Flowit draws
  later nodes on top) and in the order of the code. No width or height: the
  layout sizes a frame to its members. The id cannot be a flow id: a flow id's
  one unescaped `/` is followed by `<kind>:`, and `frame` has no `:`; a data
  id starts with `#`. Every flow node of a stage, the stage node included,
  has `parentId` on its frame. A data node gets the frame of the one stage
  everything it feeds lies in, followed through the data wires (an operator
  feeds its one host, a constant or variable every reader); a value read in
  two stages and `#input` get none, since inside one frame they would pull
  the other stage's wire across it. Nodes before the first `stage()` have
  none. The frame is one per stage *name*: a name that comes back later in
  the code (`stage("a")`, `stage("b")`, `stage("a")`) has one frame holding
  both parts, as the stage names one section of the process; the exec wire
  from `b` then runs back into the frame above. The frame's colour comes from Flowit's comment palette by position.
  `blueprint_version` stays 1: no pin id, data id or `data.bind` changes, and
  every blueprint node serializes byte for byte as before (the golden diff is
  the frames and `parentId` only). A consumer that reads only `type:
  "blueprint"` nodes is unaffected; one that treats every node as a blueprint
  node would see one node without pins per stage. This is the one exception
  to stability within a version named above: additive node types, and a
  reader checks `type`. The only consumers are this
  engine's editor, which loads the comment plugin with the frames, and the
  Go tests; the CLI and MCP pass the document through. The Flowit copy before
  (`main` at 5f024fa) knows neither `parentId` nor `frameFlow`; it is replaced
  by the release 0.7.0 in the same change, so no served page pairs the new
  document with the old bundle. The schema copy in `diagram/testdata` is that
  of 0.7.0 too, and the patch that added the pin and field keys of 0.7 to the
  old copy is gone.
