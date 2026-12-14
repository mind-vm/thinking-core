# ADR-0035: The engine is reachable as an MCP server; publishing is not a tool

- **Status:** Working
- **Confidence:** Medium — built and reviewed; the built binary was driven by a real MCP client against Postgres (start, signal, pause, resume, kill, refusals); not yet used by a coding agent on a real tenant
- **Decided:** 2026-12-14
- **Last reviewed:** 2026-12-14
- **Consumers:** the workflow engine's start path (`StartSpec`, the `agents`
  row, the `started` event), the API's agent routes, and a new `workflow mcp`
  subcommand with its package `workflow/mcpserver`
  ([ADR-0025](0025-simulation-is-a-gate-seam-that-fails-closed.md),
  [ADR-0030](0030-signals-are-buffered-per-instance-and-consumed-by-the-wait-at-commit.md),
  [ADR-0032](0032-a-shadow-run-reads-for-real-only-what-a-pack-declares-side-effect-free.md),
  [ADR-0033](0033-a-replay-answers-a-new-version-from-an-ended-instances-record-and-reports-where-it-leaves-it.md),
  [ADR-0034](0034-an-assistant-proposes-and-the-engine-checks-a-person-publishes.md)).

## Context

Two things are missing, and they meet in one place.

First, an instance does not say how it came to exist. Someone running the
engine cannot answer "which of these were started by a person, which by a cron
tick, which by a customer's webhook?" without reading logs. The only trace is
`foreign_input`, and that is a security flag, not a record.

Second, the assistant of ADR-0034 and an outside author can only reach the
engine over HTTP. People now work through MCP clients (an editor, a desktop
chat), and a model in such a client can do what the assistant does: read
definitions, simulate, propose. The risk is that a new door gets built without
the locks of the old ones. Three locks in this engine sit in the API, not in
the engine: the simulator guard, the signaler guard, and the admin-only pause,
resume and kill. A layer that calls the engine in process gets none of them.

## Decision

- **Origin is an audit record, never a trust input.** Each agent row gets
  `origin` (api, cron, webhook, child, mcp), `origin_ref` and `started_by`,
  written once by the insert in `startTx` and never updated. A forgotten start
  path fails loudly, because the unexported start refuses an empty origin.
  Public `Start` defaults and refuses: an embedder cannot claim `cron` or
  `child`, and cannot claim `webhook` without `Foreign`. A client of the API
  has no field for it.
- **Taint stays on `foreign_input`.** Shadow and replay keep deriving a
  scenario's origin from `foreign_input`, not from the new column. If they
  read `origin`, an instance with origin `api` and foreign text would turn
  foreign text into a person's. A test pins it, and a database constraint
  makes origin `webhook` without `foreign_input` impossible.
- **No backfill; NULL means unknown.** Old API and CLI starts cannot be told
  apart from each other. A partial backfill (children from `parent_id`,
  webhooks from `foreign_input`) would make NULL mean "unknown" for some rows
  and "api" for others. The API filter `origin=unknown` matches NULL.
- **A child inherits `started_by`.** A subtree is then attributable to the
  person who started its root. Signals and migrations are not origins, and
  continueAsNew keeps the row, so origin survives it without code.
- **The start is an event, not a step.** A `started` event carries the
  origin. It must be an `events` row: a step is prompt input, and a step here
  would move the prompt goldens. It is not a webhook event, so no webhook
  contract changes.
- **MCP is a thin layer with its own guard table.** The engine is called in
  process, so every tool states the role it needs in one table, tested
  exhaustively, and never leans on a guard that only the API enforces. A
  second interface, read by a test and compared with an allow-list, pins which
  engine methods the layer may call (the pattern of ADR-0034's facade).
- **One principal per session, and the token is resolved on every call.** The
  server acts as a principal with a token from the environment or a file,
  never a flag (argv shows in `ps`). The admin token is refused: the server
  would otherwise hold every right at once. Revocation and role changes take
  effect without a restart.
- **Tiers, each tied to roles.**
  - `read` (default, with `author`): needs `author` or `simulator`, or one of
    the two new roles. Allow-listed views of definitions, diagrams, instances,
    flow state, triggers and simulations. The instance view has no output,
    failure, suspension, key or budget: the API shows those to any principal,
    and an MCP client's model should not inherit that.
  - `author`: mirrors the `author` pack, in a principal mode with tenant-wide
    reach as over HTTP. Case ids are required, writes take an explicit
    idempotency key, and the facade's method set is pinned.
  - `scenarios`: mirrors `author.scenarios`. Exclusive: it cannot be combined
    with `read` or `author` in one session, because those show code.
  - `contents` (new role `mcp.contents`, off by default): outputs, steps,
    events, signal payloads, approvals. Parity with what the API already shows.
  - `ops` (new role `mcp.ops`, off by default): start, signal, pause, resume,
    kill.
- **Two new roles that `author` cannot hold.** The token that writes code
  must not also read or steer production. The names are dotted and reserved,
  because role names double as approver roles and a plain `operator` could
  already be some tenant's approver role and silently gain powers. The API does
  not honour them.
- **MCP starts are `Foreign`.** The text an MCP client sends is a model's, not
  a person's. It is decided through `foreign_input`, so it reaches the
  instance as untrusted. Origin `mcp` only says where it came from. `resume`
  takes no message, because a resume message is trusted person text.
- **Never tools, pinned by a test:** publish, decline, confirm criteria, close
  a case; approval decisions, input answers, agent messages; shadow runs and
  replays; and everything administrative (definition put, principals,
  webhooks, inbound secrets, migrations, kill-version, unwatch, shadow budget,
  kill-tenant). Publishing is a person's act (ADR-0034). A tool for it would
  turn a model's output into a person's decision.
- **stdio only.** Streamable HTTP is a second network surface. A session id
  would have to be bound to the bearer token on every request, or a stolen
  session id plus any valid token acts as the first principal. It also needs
  Origin checks against DNS rebinding. The server is built over a resolved
  caller and a resolver so that HTTP can later mount under `serve` behind the
  existing auth.
- **The SDK sits in the workflow module, unlike `ext/mcp`.** `ext/mcp` is a
  client in its own module so that deployments without MCP do not carry the
  SDK. The server is a subcommand of the one workflow binary and image, and it
  calls the engine in process. A separate module would need its own binary,
  tags and workspace. Library users who import `workflow` still compile none
  of the SDK; the cost is lines in `go.sum`. The SDK version is pinned to
  match `ext/mcp`.

## What it cannot do

- **Be stronger than the database credential.** The stdio process holds
  `WORKFLOW_DATABASE_URL`. Whoever holds that outranks any token. The token
  decides tenant, tiers and the name on the record, not isolation. Run it
  beside the engine (container, sidecar, ssh), not on a laptop with production
  credentials.
- **Enforce the scenario writer's blindness.** Tier exclusivity is a choice of
  whoever launches the server. Two sessions with different tiers can still
  exist. The backstop is the engine's rule that the proposer differs from every
  scenario's author.
- **Make origin tamper-proof.** It is written by the engine, but it is a
  record for people. Anything that needs a guarantee reads `foreign_input` or
  the role, not origin.
- **Guard an exported replay case by itself.** A scenario exported from a
  replay (ADR-0033) carries recorded production answers. Run as an ordinary
  simulation, it would put them into a report that a `simulator` can read. The
  export therefore writes a top-level `case` block (instance, replay,
  exported_at), and the engine's `StartSimulation` refuses a scenario with that
  block for every actor, admin, `replay` and `shadow` included: the stored
  report is read through `Simulation()`, which takes no actor, so a server-side
  run would put the production answers in front of any `simulator`. The in-process
  run and the CLI stay allowed: the file is local and the operator already has
  the data. This is an accident guard, not a security boundary. A person can
  strip the block. It stops a model, or a careless script, from running such a
  scenario through a tool that has no reason to see the data; the author tier's
  `start_simulation` is refused by the same rule.
- **Untrusted text.** Criteria, scenario names, contents and signal payloads
  reach the client's model. Its harness owns its injection handling.

## Consequences

- A migration (0028) adds the three columns, four constraints declared
  `NOT VALID` (no scan under the table lock; old rows are NULL and satisfy
  them anyway) and a partial index. Old instances stay unknown.
- A new event type reaches `Events()` and the stream. The flow fold ignores it
  and no webhook fires. Tests that count all events of an instance must filter
  by type.
- `serve` and `workflow mcp` must agree on the authoring packs and
  capabilities. A proposal accepted at propose time and refused by the check
  worker is the failure of drift, so there is one variable and a startup check
  for it.
- `workflow mcp` does not migrate. It probes for the column and says to run
  `workflow migrate`.
- Core is unchanged. Release `workflow/v0.10.0`.
- ADR-0034's rule "an assistant has no publish method" now has a second face:
  the MCP tool list has none either, and a test pins it.

## What would change our mind

- A need for remote clients. That means HTTP, with the session bound to the
  token, and this record would be revised, not stretched.
- Tenants that want a role other than a dotted name for `contents` and `ops`,
  or want approvals through MCP. Approvals are a person's decision (ADR-0034),
  so that would need its own record.
- A reason to trust origin in policy. Today it cannot be trusted that far,
  because an embedder sets it. It would need to be derived by the engine alone.
- Exported cases that need more than an accident guard, for example when a
  simulator-only actor is a different party from the operator.

## Revisions

- 2026-12-14 — Written before the build (Phase 2.7 PR0). Status moves to
  Working when the build ships.
- 2026-12-14 — Built (PR #151 to #155). From the reviews: exported cases are
  refused by server-side simulations for every actor, admin included, because
  the stored report is readable by the simulator role; the scenarios tier is
  pinned by a behavioural test (exactly four tools, no code in any answer),
  not only by a golden file; an MCP start's first step says "(started over
  MCP)"; tool arguments are decoded from the bytes as sent, so large numbers
  and `null` arrive exactly (the SDK's typed registration rounds them); a
  panic in a tool is an internal error, not the end of the session.
- 2026-12-14 — Revised before the build (Phase 2.8 PR0): HTTP is decided, no
  longer deferred. `serve --mcp` mounts `/v1/mcp` on the API's listener, off by
  default. The bearer token is resolved by the same code as the API, and the
  admin token is refused with the same reason as over stdio. The SDK binds the
  session to the token, so a second principal presenting the first one's
  session id gets 403, and the token is still resolved on every tool call, so
  revocation is immediate. A verifier error is never returned raw (the SDK
  would put it in a 500 body, and a database error could carry SQL). Tiers are
  chosen per session on the initialize request, with the same exclusivity
  rules, and cannot change later. Origin is checked against an allow-list and
  the loopback Host check stays on, as the MCP specification asks of a server
  that listens on a local address. This closes the caveat that the database URL
  outranks the token for remote clients: they hold only a token. stdio stays as
  it is. Status stays Working until the HTTP build ships.
- 2026-12-14 — HTTP built (PR #162). `serve --mcp` mounts `/v1/mcp`. Found while building: the SDK calls its server factory on every request, so a session was built and logged twice until it was cached per session; `http.CrossOriginProtection` lets cross-origin GETs through, so Origin is checked explicitly; `--mcp-allowed-origins` does not give browsers access (documented as unsupported, malformed entries fail startup). Verified with a real HTTP client: 21 tools, no publish tool.
