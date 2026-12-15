# ADR-0037: A diagram edit is a typed source change that enters the authoring loop as a case of its own

- **Status:** Working
- **Confidence:** Medium — built and run live with an author, a publisher and a second author over HTTP, MCP and the CLI against a real database, and every refusal in the plan behaved as written; no customer has edited a diagram yet, and the label rewrite is still the part most likely to meet a spelling nobody planned for
- **Decided:** 2026-12-15
- **Last reviewed:** 2026-12-15
- **Consumers:** the diagram (`diagram.Generate`, `Compare`, the Flowit
  envelope), a new pure `diagram.Apply`, the authoring cases and proposals
  (`Propose`, `PublishProposal`, the proposal `Review`), a new
  `Engine.EditDiagram`, the HTTP authoring routes, `workflow diagram edit`, and
  the MCP tier `author`
  ([ADR-0029](0029-the-diagram-is-derived-from-the-ast-calls-are-located-by-call-site.md),
  [ADR-0034](0034-an-assistant-proposes-and-the-engine-checks-a-person-publishes.md),
  [ADR-0035](0035-the-engine-is-reachable-as-an-mcp-server-publishing-is-not-a-tool.md)).

## Context

The diagram is the customer's view of a workflow, generated from the code and
never drawn (ADR-0029). A customer who sees "über Limit" and "finance, 2 days"
will want to change the limit and the days there. The Fachkonzept promised this
in §20.6 and said the change must go through the same check as any other.

Three facts shape the answer. The diagram cannot be the source: node ids are
structural and a branch id contains its `when` label, so a label change renames
the node. The authoring loop has no stored draft: a case holds intent,
criteria and scenarios, and a proposal is a snapshot. And what a diagram edit
touches is exactly the set of controls a person publishes against: who
approves, above what amount, by when. An edit that could publish itself would
let one person weaken a control and ship it.

## Decision

- **Three typed operations, addressed by node id.** `set_threshold`,
  `set_deadline` and `add_approval`. Each is a minimal text splice at the AST
  position (the way the mutant package splices), so every byte outside the
  edit stays identical. Anything ambiguous is refused with a machine-readable
  code and a message that says what to do next. Up to ten edits per call, in
  order, all or nothing; each resolves its node against the graph the previous
  one produced.
- **Recognised shapes only.** A threshold is a `>`, `>=`, `<` or `<=` where one
  side is a plain non-negative decimal literal, or a top-level `const` with a
  single binding that is used once. A shared constant is refused, naming the
  lines: changing it from a diagram would change every use. A deadline is the
  `ms("...")` string of an approval `ttl`, a signal or fork `timeout`, or a
  sleep `duration`, also as the default of `x ?? ms("...")`. Adding a deadline
  where none exists is refused, because it changes what happens on expiry.
  An added approval goes before or after an agent, approval, effect or wait
  that sits directly in the body, a braced `if`/`else` block or a `try` block;
  never in a loop, a switch case, a helper, an `all`/`race` thunk or a
  condition.
- **The `when` label follows the number, or the edit is refused.** Exactly one
  unambiguous spelling of the old number in the label (`10000`, `10.000`,
  `10 000`, `10,000`, with a no-break space or an apostrophe) is rewritten in
  the same spelling, and the answer reports the id rename. Several numbers, or
  the old one twice, need an explicit `label`. A label with no number is kept.
  Comments that still name the old value are not rewritten: they come back as
  warnings with their line numbers.
- **Proof by regeneration.** After each edit the graph is built again, which
  also runs the script check. Every base node must exist under the same id or
  its reported new id, with the same type and label; the added nodes must be
  exactly the declared ones; the edited field must read back as the new value.
  Otherwise the edit fails as internal ("could not be applied safely"), never
  as a changed script.
- **The diagram says what it can edit.** Each node carries `data.edits`: the
  allowed operations with their current values, or a near miss with `blocked`
  and the reason. `Changes` gains `edited`, because `Compare` sees ids and
  labels only, and a threshold behind a label without a number would otherwise
  change the script and show an empty diff. `DiagramVersion` stays 1; ids do
  not change.
- **The result is a new authoring case, `origin = diagram`.** It is made on the
  latest published version (a stale base is a state error that says to reload),
  with the base's exact agent pins, because an unpinned draft would resolve
  `klassifizieren@1` to the newest version and a threshold edit would upgrade
  an agent silently. Criteria, interface and scenarios are copied from the case
  that published the base, scenarios marked `carried`; the confirmation is not
  copied, because after confirmation a criterion can only be added to, and a
  criterion the edit made false could then never be fixed. Each edit is a row
  in `diagram_edits`: who, via which surface, hash before and after, the applied
  steps and the full draft. A newer edit on the same case supersedes its older
  drafts: an earlier proposal of the case goes stale, so nobody publishes a
  revision that silently drops a later edit.
- **Withdrawing a carried scenario is allowed, only before confirmation.** An
  author names it, it is recorded and shown in the review, and the criteria
  hash then covers the names of the carried scenarios that remain, so a
  confirmation given earlier no longer matches. Without this, a scenario that
  encodes the old threshold would block the edit for good; with it only a
  visible, attributed decision can lift it.
- **No self-publish, and not a self-read either.** The editor needs `author`
  (or Admin); an actor named `agent:...` is refused. ADR-0034 is unchanged
  (an author never publishes, the publisher is not the proposer), and it was
  not enough: an Admin holds no `author` role and is not the proposer, so a
  rule that compares only with the proposer let an Admin publish what they
  had edited. So for any proposal on a diagram case, `PublishProposal` also
  refuses the case's opener and everyone named in `diagram_edits.by_name`, and
  `ConfirmCriteria` refuses the editors and the people who withdrew a scenario:
  the confirmation is an independent read. A diagram edit therefore needs
  three people in three roles: one who edits and proposes, one who confirms and
  publishes, and one who wrote the scenarios.
- **No simulation in the edit request.** There is one judge on the simulation
  queue, no second judge under an HTTP time limit, and no transaction should be
  held while simulating. The answer is a static preview (added, removed,
  relabelled and edited nodes, arms that need a scenario, warnings). The
  proposal check judges, and the review shows the edits in the customer's words,
  the value changes, and the carried scenarios that passed when the base was
  published and fail now.
- **A refused draft keeps the edit.** An edit that lands in a case that is
  already confirmed and has scenarios is proposed in the same request, in a
  savepoint. If the draft is refused (for example a role that does not exist
  in the catalogue), the edit stays stored and `next` names the refusal; the
  author does not lose the work.
- **Surfaces.** The engine, HTTP, `workflow diagram edit` (pure offline, and
  against a database, plus `workflow case propose-edits` and
  `workflow case withdraw`), and the MCP tier `author` with `diagram_edit`,
  `diagram_edit_propose`, `case_withdraw_scenarios` and the read tool
  `case_diagram`. The draft is read before it is proposed: a refusal for a
  stale hash does not echo the current hash, so a draft is never proposed
  unseen. The review says "über MCP" for an edit that came that way. The
  in-process assistant gets no new function, so no prompt golden moves; a
  stored draft for it is deferred.

## What it cannot do

- **Prove that comments and criteria match the new value.** A comment saying
  "über 10 000 EUR" survives an edit to 15 000 and produces a warning, not a
  fix. A criterion written in words is the case's text, and only a person
  reading the review sees that it is now false (the carried scenarios fail
  instead, which is the visible signal).
- **Stop one person with two tokens.** The rule compares names. The record
  shows both names and the way each came in, which makes it visible, not
  impossible.
- **Edit shapes outside the closed list.** An operator change, a deleted
  approval, a new deadline, a `switch` or `&&`/`||` condition, an approval
  inside a loop or a thunk are refused with the reason. The customer asks the
  assistant, which writes code and goes through the whole loop.
- **Give a narrower role.** The editor needs `author`, which can also write
  code through the assistant's cases.
- **Restrict who may continue or withdraw.** Any author may follow up on
  another author's diagram case, also a confirmed one (the follow-up
  proposes again and the person who publishes reads the review), and any
  author may withdraw carried scenarios before the confirmation (the
  confirmer sees the withdrawal and the hash changes). Accepted: the visible,
  attributed record is the control, not a per-author lock.
- **Scope idempotency keys to a person.** A key is tenant-wide, as for every
  authoring write: a retry with the same key and the same body returns the
  first answer, whoever sends it. Accepted, the same as the existing pattern.

## Consequences

- Migration 0030 adds `origin`, `carried_from` and `withdrawn` to the cases,
  the table `diagram_edits`, and `proposals.diagram_edit`.
- The diagram envelope golden moves on purpose (`data.edits`), and
  `Changes.edited` is added. The MCP tool golden moves (three tools). No prompt
  golden moves, and the assistant's pack is unchanged.
- ADR-0034 and ADR-0029 each get a Revisions line.
- A case now has an origin, and the review, the confirmation and the
  publication each read it: a diagram case has rules an ordinary case does
  not (editors and openers neither confirm nor publish, a newer edit
  supersedes an older proposal).
- A threshold edit can rename a node (and renumber `#n` suffixes), so every
  answer reports the renames, and the review lists them.
- Core is unchanged, and there is no new script function.

## What would change our mind

- A real need for operator changes or deleting an approval. That changes what a
  control does, not how much it asks, and needs its own record.
- A tenant that wants one person to edit and publish, for example a small
  team. That needs an audit trail and an explicit setting, and it would be a
  new ADR against ADR-0034, not a flag here.
- Labels that real customers write in a form the spelling list does not cover.
  The refusal is safe, but if it is common the rule is too narrow.
- A narrower `editor` role, once a tenant wants customers who may edit only in
  the diagram.

## Revisions

- 2026-12-15 — Written before the build (Phase 2.9 PR0). Status moves to
  Working when the build ships and a live run with an author and a publisher
  has happened.
- 2026-12-15 — Built (PR #166 to #173) and run live (`docs/workflow/bericht-phase-2-9.md`).
  What changed against the plan: the claim that the existing rule stops an
  Admin from publishing their own edit was false and is now a rule of its own
  (editors and openers do not publish, Admin included); editors and
  withdrawers do not confirm; a newer edit supersedes older drafts; an
  auto-proposal that the draft check refuses keeps the edit; MCP got
  `case_diagram` and stale-hash refusals stopped echoing the hash. Live: a
  Mahnfrist edit (45d) went through alice (edit), bob (confirm, publish) and
  carol (scenarios) to version 2 with no regression; a threshold of 15 000 was
  blocked with the three regressions the plan predicted; the controlling
  approval over MCP was blocked on the uncovered arms; a stale base was a 409.
  Status moves to Working, Confidence to Medium.
