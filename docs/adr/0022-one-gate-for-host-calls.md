# ADR-0022: One gate for every host call — classes, a three-valued policy, structured grants

- **Status:** Exploring
- **Confidence:** Medium — built, CLI-tested, no second host yet
- **Decided:** 2026-12-11
- **Last reviewed:** 2026-12-12
- **Consumers:** every pack (they bind through `Sandbox.Func`), the CLI and
  `serve` (who answers an approval), the future engine (tenant policy).

## Context

[ADR-0008](0008-sandbox-is-the-trust-boundary.md) made the sandbox the trust
boundary but left each pack to call the policy itself. The copies drifted, and
a pack that forgot the check said nothing about it. Approvals were also free
text in the pack's own words, remembered by question.

## Decision

- **One gate.** A pack binds a Go function only through `Sandbox.Func`, which
  wraps it. Policy, call counting, result size, the observer and events happen
  in one place.
- **Each function has a `Class`** (Read, Compute, Write, External,
  Irreversible). A policy decides on the class, so a new function in a pack is
  covered without editing it.
- **The policy is three-valued:** Allow, Deny, Approve. A refusal a person can
  overturn is Approve, not Deny; Deny is final. A denial is a catchable throw
  at the call, carrying a reason written for the model.
- **Grants are structured** (`GrantKey{Session, Func, Key}`), not question text,
  so what a person approved is listed and revoked by what it was.
- Limits (call count, result bytes) are **off by default in the core**; a host
  sets them.

## Consequences

**Buys.** A pack cannot silently skip the policy; the same policy serves CLI
and engine; grants are auditable.

**Costs.** Every pack needed converting (#41); `PolicyChecker` became `Policy`,
which broke downstream implementers at compile time. Class is a coarse
instrument: `exec` and a mail are both Irreversible.

## What would change our mind

- A policy that needs the arguments, not the class, in more than one host: the
  gate should pass richer targets.
- A pack that must bypass the gate for a legitimate reason.

## Cost of change

The exported `Policy`, `Class` and `GrantKey` are the bill, landing on any
downstream pack author or store implementer.

## Revisions

- 2026-12-11 — Written from #41. Revises parts of
  [ADR-0008](0008-sandbox-is-the-trust-boundary.md), which says so in its own
  Revisions.
- 2026-12-12 — Two things the engine added behind the same gate (Phase 1.1).
  **Grants are one-time there:** the engine wraps the grant store so a yes
  covers the one call it was asked about (the approved call passes its own
  re-runs through `Call.Resolved()`), except for grant names whose functions
  are all External, such as a host approved for `fetch`, which `allowUrls` also
  relies on (#62). **Taint:** `FuncSpec.Untrusted` (core v0.11.0, #59) marks
  functions that return text a third party wrote, so a policy can ask a person
  when an allowlisted Irreversible call's target appears in such a result
  (#66). Both live in the engine's policy and grant wrapper; the core's gate is
  unchanged. Related: [ADR-0024](0024-outbox-for-effects.md).
