---
description: Run the workflow engine as an MCP server over stdio or HTTP — tiers of tools for reading, authoring, scenario writing, contents and operations, acting as a principal.
sidebar:
  order: 9
---

# `workflow mcp`

`workflow mcp` serves the workflow engine to an MCP client (Claude Code,
Claude Desktop, any other) over stdin and stdout. It acts as one **principal**,
never as the tenant, and offers only the **tiers** of tools you ask for.
Design and reasons: [ADR-0035](../adr/0035-the-engine-is-reachable-as-an-mcp-server-publishing-is-not-a-tool.md).

This is the workflow binary's subcommand, not the `agentloop` CLI. It is stdio
only: a client starts it as a child process.

## Before you start

1. The schema is migrated: `workflow migrate`. `workflow mcp` never migrates;
   it checks that the schema is current and says `run workflow migrate` if not.
2. `workflow serve` runs somewhere. `workflow mcp` only inserts jobs; proposal
   checks and queued simulations are worked by `serve`. Start both with the
   same `--authoring-packs` (or `WORKFLOW_AUTHORING_PACKS`), or a proposal is
   accepted here and refused by the check there.
3. A principal exists, with the roles of the tiers you want. One principal per
   job is the point:

   ```sh
   # read,author: writes workflows, runs simulations
   workflow principal create --tenant "$TENANT" --name claude-author --roles author,simulator
   # contents: reads outputs, failures, steps, signal payloads, approvals
   workflow principal create --tenant "$TENANT" --name claude-contents --roles mcp.contents
   # ops: starts, signals, pauses, resumes, kills
   workflow principal create --tenant "$TENANT" --name claude-ops --roles mcp.ops
   ```

   `author` cannot be combined with `mcp.contents` or `mcp.ops`: the token that
   writes code must not read or steer production. The token is printed once. The
   tenant's own token is refused.

## Flags and environment

```
workflow mcp [--tools read,author] [--authoring-packs a,b] [--token-file FILE]
```

| | |
|---|---|
| `WORKFLOW_DATABASE_URL` | the engine's Postgres (required) |
| `WORKFLOW_MCP_TOKEN` | the principal's token; or `--token-file FILE`. There is no `--token` flag: argv shows in `ps`. |
| `--tools` | tiers to offer, default `read,author` |
| `--authoring-packs` | packs a proposed workflow may name; default `WORKFLOW_AUTHORING_PACKS`. Needed for the `author` tools. |

Logs are JSON on stderr (with the session id, a fresh uuid per process, which
`start_instance` records as `origin_ref`). Stdout carries only the protocol.

The token is looked up again on every call: revoking the principal or changing
its roles takes effect on the next call, without a restart.

## Tiers

| tier | role the principal needs | tools |
|---|---|---|
| `read` | one of `author`, `simulator`, `mcp.contents`, `mcp.ops` | `definitions_list`, `definition_get`, `diagram`, `instances_list`, `instance_get`, `instance_counts`, `flow_state`, `triggers`; with `simulator`: `simulations_list`, `simulation_get`, `simulation_coverage`. Instances are shown without output, failure text or business key. |
| `author` | `author` (`simulator` for simulate, coverage, start_simulation) | the authoring assistant: `catalog`, `cases_list`, `open_case`, `revise_criteria`, `add_criteria`, `case_info`, `check_workflow`, `simulate`, `coverage`, `propose_workflow`, `proposal_get`, `start_simulation`; diagram edits: `diagram_edit`, `case_diagram`, `diagram_edit_propose`, `case_withdraw_scenarios` |
| `scenarios` | `author` | the scenario writer: `catalog`, `case_brief`, `check_scenario`, `submit_scenarios`. Never combined with `read` or `author`: those show the code. |
| `contents` | `mcp.contents` | `instance_detail`, `instance_steps`, `instance_events`, `instance_signals`, `approvals_list`: what the HTTP API shows a principal, including text customers and models wrote |
| `ops` | `mcp.ops` | `start_instance`, `signal`, `pause`, `resume`, `kill` |

`mcp.contents` and `mcp.ops` are off by default, cannot be held together with
`author` (the token that writes code must not read or steer production), and
are honoured by the MCP server only; the HTTP API's rules are unchanged.

An instance started with `start_instance` records `origin: mcp`, the session id
and the principal, and its input is treated as foreign text, not as something
a person said. `resume` takes no message for the same reason.

**Never tools:** publishing, declining or confirming criteria, closing a case,
deciding an approval, answering an input, messaging an agent, shadow runs and
replays, and every write to definitions, principals, webhooks and secrets.
Those stay with a person, over the CLI or the API.

## Security model

The process holds `WORKFLOW_DATABASE_URL`, and whoever holds that is stronger
than any token. The token decides the tenant, the tiers and the name on the
record; it is not isolation. Run `workflow mcp` beside the engine (in the
container, a sidecar, over ssh), not on a laptop with production credentials.

## Client configuration

Through the engine's container (the usual way), with the token in the
container's environment or a mounted file:

```json
{
  "mcpServers": {
    "workflow": {
      "command": "docker",
      "args": ["exec", "-i", "-e", "WORKFLOW_MCP_TOKEN", "workflow", "/workflow", "mcp", "--tools", "read,author"],
      "env": { "WORKFLOW_MCP_TOKEN": "<the principal's token>" }
    }
  }
}
```

That is the `mcpServers` block of Claude Desktop's `claude_desktop_config.json`
and of Claude Code's `.mcp.json`; for Claude Code:

```sh
claude mcp add workflow --env WORKFLOW_MCP_TOKEN=<token> -- docker exec -i -e WORKFLOW_MCP_TOKEN workflow /workflow mcp
```

`-i` keeps stdin open and no `-t` is given: a terminal would add carriage
returns to the protocol. The container is named `workflow` here; use yours.

Locally, against a development database:

```sh
export WORKFLOW_DATABASE_URL=postgres://postgres:postgres@localhost:55432/postgres?sslmode=disable
workflow migrate
claude mcp add workflow --env WORKFLOW_DATABASE_URL="$WORKFLOW_DATABASE_URL" --env WORKFLOW_MCP_TOKEN=<token> -- workflow mcp --tools read,contents
```

## Over HTTP: `serve --mcp`

For a client that cannot start a process beside the engine, the API listener
can serve the same tools at `/v1/mcp` (streamable HTTP). It is off by default:

```sh
workflow serve --role=server --mcp --mcp-allowed-origins https://app.example   # or WORKFLOW_MCP_HTTP=1
```

The client holds only a principal's token, never the database URL, which closes
the caveat above for remote clients. The rules differ from stdio in these ways:

- **The token is the `Authorization: Bearer` header of every request**, checked
  by the same code as the API. The tenant's own token, an unknown one and a
  revoked one are `401`. A session is bound to its token: another token
  presenting the session id gets `403`. The token is also resolved again on
  every tool call, so a revocation or a role change takes effect at once.
- **Tiers are chosen per session**, on the initialize request:
  `/v1/mcp?tools=read,contents` (default `read,author`). The same exclusivity
  and role rules as `--tools` apply, a refusal names the reason, and a later
  request cannot change them.
- **Origin.** `--mcp-allowed-origins` (comma separated, `scheme://host[:port]`)
  admits requests that carry an `Origin` header from those origins: same-origin
  pages and non-browser clients. Any other `Origin` is `403`, and so is a
  cross-site browser fetch. There is no CORS handling (no preflight answer), so
  cross-origin browser pages are not supported. Clients that are not browsers
  send no `Origin` and need no entry. A malformed entry, `null` included, stops
  `serve` at startup and names the entry. On a loopback listener a request
  whose `Host` is not loopback is `403` (DNS rebinding).
- **Limits.** Request bodies are capped at 1 MiB and an idle session closes
  after 30 minutes.
- An instance started over HTTP has origin `mcp` and `origin_ref` equal to the
  session id.
- The endpoint is plain HTTP on the API's listener: put TLS in front of it
  before it leaves a trusted network, as for the API.

Claude Code:

```sh
claude mcp add --transport http workflow "https://workflow.example/v1/mcp?tools=read,author" \
  --header "Authorization: Bearer <the principal's token>"
```

or in `.mcp.json`:

```json
{
  "mcpServers": {
    "workflow": {
      "type": "http",
      "url": "https://workflow.example/v1/mcp?tools=read,author",
      "headers": { "Authorization": "Bearer ${WORKFLOW_MCP_TOKEN}" }
    }
  }
}
```
