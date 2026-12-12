# ADR-0028: Children are agents; a parent waits on an event suspension

- **Status:** Working
- **Confidence:** Medium — locking, waking, kill and all/race are tested under `-race` with concurrent children and mutation-checked, and the lead example runs against Postgres with real processes; nothing has run under production load
- **Decided:** 2026-12-12
- **Last reviewed:** 2026-12-12
- **Consumers:** workflow scripts that call `agent()`, `all()` and `race()`
  ([ADR-0027](0027-a-workflow-is-a-program-run-of-the-agent-loop.md)); the
  simulator, which must give the same answers.

## Context

A workflow step that needs judgment hands it to an agent and waits for the
answer, possibly for hours, possibly for several at once. The engine already
runs, pauses, kills, budgets, traces and simulates agents. A second kind of
"sub-task" would need all of that again, and would drift from it.

## Decision

- **A child is an ordinary agent row** with `parent_id`, started from an agent
  definition pinned by the workflow. It has its own session, budget, approvals
  and events. Workflows cannot name workflows: a child that waits for children
  of its own is a design nobody has asked for, and refusing it rules out cycles.
- **The parent waits on `wf.wait`, an event suspension.** The call is `Write`
  class and `Untrusted`: its result is what other agents wrote. Its handler is
  pure: it suspends, or returns what the engine delivered. Whether the wait is
  over is decided by the engine, never by the script.
- **The wait is evaluated at commit, on both sides.** When the parent's phase
  commits leaving it waiting, and when a child ends, the same function looks at
  the children and delivers a result if the wait is satisfied. Either side can
  be second, so neither can lose the wake-up. Delivery is exactly once: the
  parent row lock, the move out of `waiting`, and a pending-resume guard each
  refuse a second.
- **Lock order is parent before child, always.** A child's commit, kill and
  failure lock the parent first; a parent's kill locks itself, then its
  children. The bulk kills (a tenant, a version) take their rows in one order of
  their own, because a list walked by id would interleave parents and children
  of different families. Tests that hold a commit between its two locks fail if
  the order is reversed; nothing proves a writer that skips the order cannot
  lose a wake-up, so the rule is a convention the tests enforce.
- **`all` fails at the first failed branch in listed order**, not in time order,
  which a re-run could not reproduce. **`race`** takes the first child to end
  (first listed on a tie), kills the rest in the committing transaction and
  returns `{index, value}`.
- **A deadline is a job, and a no-op unless it is still the open wait.**
  `{timeout}` schedules one for `(agent, seq, index)`; it writes `wait_timeout`,
  kills the children and the script gets a catchable `WorkflowTimeout`. A
  deadline after the wake, or on a paused parent, does nothing or snoozes.
- **A script that throws after it started children kills them.** The library
  runs a `cancel` wait, which ends at once and kills the listed children, then
  rethrows; the error stays catchable like any other.
- **Taint crosses the boundary both ways.** A child's first message is what the
  parent's script computed, which may be another agent's answer, so it is not
  text a person wrote; the child's taint check also reads the parent's untrusted
  results. In the parent, `wf.wait` being `Untrusted` makes an address that only
  a child produced need approval before a mail goes to it.
- **A child's answer is judged by its definition's output schema.** An answer
  that violates it after the corrections is delivered as a failure, so `agent()`
  throws; the simulator applies the same check to a stubbed answer.

## Consequences

**Buys.** Children inherit budget, pause, kill, watch, tracing, approvals and
simulation. One suspension reason serves `agent()`, `all`, `race` and later a
signal. A parent never polls, and a lost wake-up has no place to hide.

**Costs.** A parent that waits is re-run from the top on every wake, so a
workflow with many waits pays for its cached calls each time (about 0.2 s per
resume at 200 cached calls). Each child has its own budget and there is no
aggregate per instance; the call cap (500) is what bounds a script.

## What would change our mind

- A second kind of waiter (a signal, a timer) that cannot be a delivery to an
  event suspension.
- A workflow that needs children of children, or a per-instance budget.
- A lost wake-up or a deadlock found anywhere: the order would have to be
  enforced by construction, not by convention.

## Cost of change

Medium. The wait payload, the delivery and the commit-time evaluation are
stored: changing them means supporting old suspended runs. The lock order is
inside the engine module.

## Revisions

- 2026-12-12 — Written with the lead example (Phase 2.3, PR9); the mechanism
  shipped in PR4 and PR7.
