---
description: Run agentloop from the terminal — durable sessions, a machine-readable output mode, workspace file access, and commands.
sidebar:
  order: 1
---

# The CLI

`cmd/agentloop` is the engine as a command. It discovers `AGENTS.md` and
`SKILL.md` from a project directory, composes the default capability bundle,
and runs turns against any OpenAI-wire-compatible endpoint.

```sh
go install github.com/mind-vm/thinking-core/cmd/agentloop@latest

export OPENAI_API_KEY=sk-...
agentloop "What's 12 * 7? Reply with just the number."
```

Each release tag also publishes prebuilt archives on GitHub, so no Go toolchain is
needed: `agentloop_<version>_<os>_<arch>` is the stock CLI and
`agentloop-mcp_<version>_<os>_<arch>` is the MCP-enabled one. Both contain a binary
named `agentloop`. `go install github.com/mind-vm/thinking-core/ext/mcp/cmd/agentloop@latest`
remains the source route to the MCP build.

`agentloop doctor` checks the whole setup in one command: the resolved
endpoint and model, one real request to confirm it answers, the workspace it
would work in, and what it is permitted to do.

## Two output modes

By default the loop's activity streams to stderr and **stdout carries only
the agent's answer** — no banner, no framing — so capturing it works:

```sh
answer=$(agentloop run "summarise the README")
```

With `--json`, stdout becomes newline-delimited JSON: one object per run
event, then a terminal `result` object. This is the mode another program
should drive.

```sh
agentloop run --json "audit the error handling" \
  | jq -c 'select(.type == "result")'
```

The exit code says how the run ended, so nothing has to be parsed to find
out: `0` completed, `1` error, `2` max iterations reached, `3` usage.

## Sessions

Every run is recorded in a SQLite database, so a conversation survives the
process:

```sh
agentloop run --session review "read the diff and tell me what changed"
agentloop run --continue "now check the tests cover it"

agentloop sessions ls
agentloop sessions show review
agentloop sessions rm review
```

The database is `$AGENTLOOP_DB`, else `$XDG_DATA_HOME/agentloop/`, else the
platform's per-user application directory; `--db` overrides all three.
`--ephemeral` writes nothing at all.

Several `agentloop` processes can share one database — it runs in WAL mode
with a busy timeout, so a second terminal waits for the lock rather than
failing the run.

## The workspace

`--cwd` (default: the current directory) is the project the agent reads and
edits, through `readFile`, `readFiles`, `writeFile`, `editFile`, `listDir`, `glob`, and
`grep`. Every path resolves through an `os.Root` handle, so `..`, an
absolute path, and a symlink pointing outside are all refused by the runtime
rather than by path arithmetic that has to be got right. `.git` is never
walked.

`exec(argv)` runs a command and returns `{stdout, stderr, code, timedOut}`.
A non-zero exit is a *result*, not an error — a failing build is the
information the agent asked for:

```js
const r = exec(["go", "test", "./..."]);
if (r.code !== 0) log(r.stderr);
```

There is no shell: argv is an array, so a model-authored string never becomes
a command line. The child gets an allowlisted environment, so the agent's own
API key is absent by construction. A command that outlives its timeout is
killed along with everything it spawned.

:::caution
`exec` is **not** confined to `--cwd`. Once another program is running it has
the full privileges of the user running the agent, and `os.Root` has no say
in it. What bounds it is the permission prompt and your judgement about which
commands to allow.
:::

## Permission

Anything with a consequence asks first — reaching a domain the policy has not
allowed, changing a file, running a command:

```
Allow the agent to run: go test ./...  [y/N]
```

`--approve` decides how those are answered: `prompt`, `auto`, or `deny`. The
default depends on whether anyone is there to answer — `prompt` at a
terminal, `deny` otherwise — so an unattended run fails closed instead of
blocking forever. Asking for `--approve prompt` with stdin redirected is an
error rather than a silent downgrade.

An approval is remembered for the session, across invocations. A refusal
holds for that invocation but is never stored, so a later run is free to
allow what an earlier one declined. `agentloop sessions show <id>` lists what
a session has approved; `agentloop sessions revoke <id>` forgets it.

Approvals and `ask()` travel the loop's suspend path: the script stops at the
call, you are asked, and the script runs again with its earlier calls replayed
from a cache, so an approved write happens once. `--json` shows the `suspend`
and `resume` events and `call` events with `cached: true`; the terminal hides
them. The CLI does not register `sleep()`; `serve` still blocks on its broker.

Reads of the workspace are **not** gated. Confined to the root they cannot
reach anything you did not point the agent at, and a prompt per file would
train you to approve without reading — the mutations are where the
consequence is.

### Questions

A question is not a permission. The agent can also `ask()` you something —
a yes/no, a choice, a line of text — and your answer goes back into its
script:

```
Deploy where?
  1) staging
  2) prod
Choose [1]
```

Questions arrive at the same terminal but are never remembered: a yes to
"archive the stale drafts?" is not a standing grant, is not answered on
your behalf next time, and does not appear in `sessions show`. Under
`--approve auto` or `deny` a question has no answer, so `ask()` fails and
the agent is told so.

### Narrowing what a run can do

| Flag | Effect |
| --- | --- |
| `--allow-exec go,git` | run these commands without asking |
| `--no-exec` | remove `exec()` entirely |
| `--no-network` | remove `fetch()` and `require('http')` |
| `--channel tool` | take scripts as native tool calls instead of code blocks (default `text`); needs a model and host that support them |
| `--approve deny` | refuse every permission request |
| `--ephemeral` | record nothing |

`--mcp name=command args...` (or `name=https://url`, repeatable) makes an MCP
server's tools functions of `require('mcp/name')`. Tools the server marks
read-only run freely; the rest ask like a write does, and `--allow-mcp name`
grants a server's tools up front. The stock binary links no MCP SDK and says so;
install the one from `github.com/mind-vm/thinking-core/ext/mcp/cmd/agentloop@latest`
(`go install`) for this flag. A stdio server inherits only `PATH`, `HOME` and a few similar
variables, never your API keys, and may still reach the network under
`--no-network`; an HTTP server is refused there.

`--no-network` pairs with the ungated reads: it is how a sensitive tree gets
worked on with no way for its contents to leave the machine.

### Recording and replaying a run

`--record run.jsonl` appends every model call of the run to a tape: the
request, the reply or error, tokens and duration, one JSON line each.
`--replay run.jsonl` answers the run from that tape instead of a provider,
so it needs no key and costs nothing:

```sh
agentloop run --record fix.jsonl --cwd ./copy-a "make the tests pass"
agentloop run --replay fix.jsonl --cwd ./copy-b "make the tests pass"
```

Only the model is replayed. The scripts and the tools they call run for
real, so start the replay from the same workspace the recording began in.
Timestamps and durations in tool output (`go test`'s timings) are ignored
when a request is matched. Anything else that changed (another message,
another `--model`, a test that prints in random order) stops the replay
with the turn and the place where the two runs part, rather than answering
a question the tape never recorded.

## Pointing at another provider

Any OpenAI-wire-compatible endpoint works — set the base URL and a model name
it recognises:

```sh
# OpenRouter
export OPENAI_BASE_URL=https://openrouter.ai/api/v1
export OPENAI_CHAT_MODEL=openai/gpt-4o-mini

# EdenAI
export OPENAI_BASE_URL=https://api.edenai.run/v3
export OPENAI_CHAT_MODEL=google/gemini-2.5-flash
```

`OPENAI_API_KEY` holds whichever provider's key, whatever the variable is
called. Run `agentloop doctor` afterwards: it makes one real request through
the same path a run uses, including the fallback for gateways that refuse to
stream, so a configuration that will not work says so immediately rather than
on the first turn.

A locally hosted model works the same way, but needs more than the URL — a
placeholder key, a longer `--timeout`, and `--context-window` set to the
window the server actually serves:

```sh
agentloop --context-window 8192 --timeout 30m "..."
```

`--context-window` is the only setting a small model really needs from you.
From it the CLI sizes the prompt budget, the compaction thresholds, the
per-turn log cap, and how much of an `AGENTS.md` rides in the prompt versus
waits behind `projectGet()`; it also installs a compactor, which an unsized
run does not have. Left unset, every one of those stays at a default that
assumes a large window. See [Running against a local
model](../start/local-models.md).
