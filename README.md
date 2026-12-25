# thinking-core

A small Go engine for LLM agents that think by writing JavaScript instead of
calling named tools. (Its loop package is `agentloop`, which was also the
repository's name until 2026-10.)

Each turn the model emits one fenced ` ```javascript ` block. thinking-core
executes it in a sandboxed [goja](https://github.com/dop251/goja) runtime.
The script keeps data by assigning to the persistent `state` object; state
is threaded into the next turn — full fidelity, server-side, never
re-serialised into the prompt. The model sees only its own `log()` output plus a compact structural
digest of what it kept. A run finishes when the script calls `answer(result)`.

```bash
go get github.com/mind-vm/thinking-core
```

This return-threading design keeps the prompt small even for many-step
runs: stale code is elided from history (only the most recent turn's script
is kept verbatim) and large data never appears in the context window twice.

## Packages

- **`agentloop`** — the reasoning loop itself: `Loop.Run` drives the
  rehydrate → prompt → execute → thread cycle for one user message.
  `Config.ReplyAdapter` (`agentloop.NativeToolCalls`) runs the call a model
  meant when it falls back to its native tool-call markup (DeepSeek DSML,
  Qwen XML, Hermes JSON, GLM, Kimi) instead of writing a script; the CLI
  turns it on.
- **`sandbox`** — the goja-based JS executor and its built-in packs:
  `require`, `http`, `fetch` + `htmlToMarkdown`, `markdown` (structured
  parsing), `ai`/`aiJSON`, `help`, and skill discovery. Every host function
  a script can call is bound through one gate (`Sandbox.Func`): a `Policy`
  decides each call by its `Class`, and a person is asked when it says so.
- **`llm`** — a small `Client` interface plus an OpenAI-wire-compatible
  implementation that works with OpenAI itself, [OpenRouter](https://openrouter.ai),
  [EdenAI](https://edenai.co), Groq, together.ai, a local vLLM/Ollama
  server, or any other gateway that speaks the same `/chat/completions`
  protocol. Rate limits (429) and upstream failures (5xx) are retried
  with exponential backoff plus jitter, honouring a `Retry-After` header
  when the upstream sends one — see `Config.MaxRetries`.
- **`llm/tape`** — record every call a `Client` answers to a JSONL tape
  (`NewRecorder`), and answer a later run from it (`Player`), so a run
  recorded against a real model becomes a test of the loop, the adapters
  and the sandbox with no key and no variance.
- **`agentloopmem`** — in-memory `SessionStore` / `StepStore` for local
  dev, one-shot CLIs, and eval suites. Not for production traffic (no
  durability, no cross-process visibility).
- **`agentloopsql`** — the durable counterpart: one SQLite-backed
  `*Store` implementing both interfaces, plus the listing and deletion a
  session manager needs. Uses `modernc.org/sqlite`, a pure-Go driver, so
  a binary embedding it still cross-compiles with nothing but `GOOS` and
  `GOARCH`. Several processes can share one database.
- **`agentlooptest`** — `StepStoreContract` and `SessionStoreContract`,
  reusable conformance test harnesses. Point them at your own store
  implementations (Postgres, SQLite, whatever) to hold them to the same
  behavioural guarantees the loop relies on — see `agentloopmem`'s own
  `contract_test.go` for the worked example, and `agentloopsql` for a
  second implementation held to exactly the same bar.
- **`agentrun`** — a run behind an HTTP API: `Event`, the loop's events
  re-cased for a JSON wire; `Stream`, a Server-Sent Events writer safe for
  the loop's goroutines that ends every run with exactly one `done`; and
  `Broker`, which holds a script's blocking `ask()` open until a person's
  reply arrives on another request, and refuses a reply from another tenant.
  No router, no auth, no store — the application keeps those.
- **`ext`** — optional `sandbox.Pack`s that are generically useful but
  don't belong in the core sandbox package: `EmailPack` (`sendEmail`),
  `SecretPack` (`secret`), `SearchPack` (`documentSearch`), `StoresPack`
  (`stores.list`/`stores.read`), `WorkspacePack` (`readFile`,
  `writeFile`, `editFile`, `listDir`, `glob`, `grep` — confined to one
  directory by `os.Root`, so `..` and symlinks cannot escape it),
  `ExecPack` (`exec` — argv only, allowlisted environment, capped
  output, and a timeout that reclaims the whole process group),
  `BlocksPack` (`emitMarkdown`, `emitTable`, `emitChart`, `emitStats` —
  render blocks a client draws, checked so a chart cannot name a column
  no row has), `OpenAPIPack`, which generates a
  `require()`-able skill — one JS function per operation — from an
  OpenAPI 3 document, and `MCPPack`, which does the same for the tools
  of an MCP server (`require('mcp/<server>')`, one script chaining
  several tool calls instead of a round-trip each; non-read-only tools
  ask first). Each takes a callback, small interface, or (for
  `OpenAPIPack`) a parsed spec, same decoupling the core packs use, so
  this package stays free of any mail/secrets/search-backend/HTTP-client/MCP
  dependency of its own. The MCP client is a *separate module*,
  `github.com/mind-vm/thinking-core/ext/mcp`, which also builds the
  `agentloop` binary that has `--mcp`.
- **`browser`** — a `browser` global that drives a real browser:
  `goto` / `click` / `type` / `text` against CSS selectors, plus
  Set-of-Marks, where `mark()` numbers every visible interactive
  element and returns `{id, tag, role, name, x, y, w, h}` for each so
  the model acts by id (`clickMark(3)`) rather than by inventing a
  selector or a pixel coordinate. Optional vision (`ask` / `askMarks`)
  arrives as a callback, same decoupling `ext` uses. Every primitive
  goes through a ten-method `Driver`; the chromedp implementation is
  a *separate module*, `github.com/mind-vm/thinking-core/browser/chrome`,
  so chromedp and cdproto stay off the dependency list of every
  deployment that never opens a browser.
- **`pool`** — `SandboxPool`, a `SandboxBuilder` that reuses one
  long-lived sandbox per session across every `Run` instead of paying
  `goja.New()` + pack-registration cost on every message. Wraps any
  other `SandboxBuilder`; see [Extending](#extending) for the
  correctness issue it has to solve to do that safely.
- **`projectctx`** — discovers project instruction files (`AGENTS.md`)
  from a checkout on disk and renders them into a prompt section. A
  layered capability: nothing in the core imports it, and an application
  opts in by passing `projectctx.Render(docs)` as `RunRequest.Context`.
- **`skills`** — discovers `SKILL.md` files in a project and turns each
  into a `Capability` the model can find with `skillList()` and read with
  `skillGet(name)`. Bodies stay out of the prompt until fetched, so a
  project can carry many detailed skills at the cost of one catalog line
  each.
- **`eval`** — an LLM-judged eval harness: a `Suite` of `Case`s (input +
  judge criteria), each dispatched through an `agentloop.Loop` and
  scored 0–10 by a judge `llm.Client`. `agentloop.Loop` and
  `agentloop.RunRequest`/`RunResult` already have exactly the shape the
  harness needs, so `Service` takes a `Loop` directly — no adapter
  interface required.
- **`evalmem`** — in-memory `eval.Store` for local dev and CI, same
  role `agentloopmem` plays for `SessionStore`/`StepStore`. Not for
  production traffic.
- **`bench`** — a reproducible comparison of code-as-action against
  plain native tool calling on retrieve → join → compute tasks: both
  agents over the same seeded fixture backends, answers checked exactly
  (no judge), tokens, turns and accuracy per model. `go run
  ./bench/cmd/bench`; see [bench/README.md](bench/README.md).
- **`redact`** — `Redactor`, a small ordered (value, placeholder) list
  that strips known secret values out of text or bytes; a nil
  `*Redactor` is a safe pass-through everywhere. `Config.Redactor` and
  `eval.NewService`'s redactor parameter both take one — see
  [Extending](#extending) for what it's wired into.

## Quickstart

```go
client, err := llm.NewOpenAI(llm.ConfigFromEnv())
if err != nil {
    log.Fatal(err)
}

caps := agentloop.DefaultCapabilities(client, "")
loop := agentloop.New(agentloop.Config{
    LLM:            client,
    Sessions:       mySessionStore, // implements agentloop.SessionStore
    Steps:          myStepStore,    // implements agentloop.StepStore
    SandboxBuilder: &agentloop.DefaultSandboxBuilder{Capabilities: caps},
})

result, err := loop.Run(ctx, agentloop.RunRequest{
    SessionID: "session-1",
    Message:   "What's 12 * 7? Reply with just the number.",
})
```

See [`examples/cli`](examples/cli) for a complete runnable program with
in-memory stores:

```sh
export OPENAI_API_KEY=sk-...
go run ./examples/cli "What's 12 * 7? Reply with just the number."
```

To point at a different OpenAI-wire-compatible gateway, set `OPENAI_BASE_URL`
and `OPENAI_CHAT_MODEL` to match it, e.g.:

```sh
# OpenRouter
export OPENAI_BASE_URL=https://openrouter.ai/api/v1
export OPENAI_CHAT_MODEL=openai/gpt-4o-mini

# EdenAI
export OPENAI_BASE_URL=https://api.edenai.run/v3
export OPENAI_CHAT_MODEL=google/gemini-2.5-flash
```

A failed request is retried up to three times by default — set
`OPENAI_MAX_RETRIES` (or `llm.Config.MaxRetries`) to tune that, or to
`0` to turn retrying off entirely.

### Scripts and state

The model writes plain scripts. Data it wants to keep goes into `state`
by adding fields (`state.rows = rows`); the next script finds it there, and
the model is shown its shape, not its values. `state` itself cannot be
replaced: `state = {…}` throws a TypeError that says to set fields instead,
and a script that declares its own `state` (`let state`, a parameter, a
function) is refused before it runs, because either would silently drop
what was kept. A Map, a Set, a class instance or a function put in state
cannot be saved as JSON; the turn's result carries a notice naming the
path. A script that throws leaves state as it was. Each script runs in its own scope, so locals do not leak
and a top-level `const` can be declared again next turn. The whole protocol
prompt is four lines (`TextEmissionSystemPrompt`). State outlives the run: the
next run on the same session starts from what the last one kept, with
`RunRequest.InitialState` laid over it key by key.

## The CLI

[`cmd/agentloop`](cmd/agentloop) is the engine as a command. It discovers
`AGENTS.md` and `SKILL.md` from a workspace directory, composes the
default capability bundle, and runs turns:

```sh
go install github.com/mind-vm/thinking-core/cmd/agentloop@latest

agentloop "What's 12 * 7? Reply with just the number."
agentloop chat
agentloop doctor
```

There are two output modes. By default the loop's activity streams to
stderr and **stdout carries only the agent's answer**, so
`answer=$(agentloop run "...")` captures what you would expect and
nothing else — no banner, no framing. With `--json`, stdout becomes a
newline-delimited stream of every run event followed by a terminal
`result` object, which is the mode another program should drive:

```sh
agentloop run --json "summarise this repo" | jq -c 'select(.type=="result")'
```

The exit code distinguishes how the run ended, so a script never has to
parse output to find out: `0` completed, `1` error, `2` max iterations
reached, `3` usage. `agentloop help` lists the flags — they map directly
onto `agentloop.Config`, so `--max-steps`, `--timeout`, and
`--history-window` mean exactly what `MaxIterations`, `RunTimeout`, and
`HistoryWindow` mean in Go.

`--context-window` is the exception: it maps onto no single field but
onto `ProfileFor`, deriving the token budget, the compaction thresholds,
the per-turn log cap, and how much of an `AGENTS.md` rides in the prompt
from the model's window. It also does two things a profile cannot
express as a number — installs a compactor, and switches project
instructions to retrieval mode (excerpt in the prompt, the rest behind
`projectGet()`). Set it for a locally hosted model; left unset every one
of those settings keeps a default that assumes a large window. An
explicit `--history-window` overrides the derived one.

`--channel` says how the model sends its scripts: `text`, a code block in
the reply, or `tool`, a native tool call. Without it GLM-5.3 Flash and
DeepSeek V4.1 Flash use `tool`, where they
[measured](docs/bench/03-action-channel.md#the-real-loop) as reliable at
about half the uncached prompt tokens; every other model uses `text`. The
reply does not stream on `tool`, so `--json-stream` keeps `text`.

```sh
agentloop --context-window 8192 --timeout 30m "..."
```

`agentloop serve --config <file>` runs the engine as an HTTP service for
backends in other languages: `POST /v1/runs` starts a run, `GET
/v1/runs/{id}/events` streams it as Server-Sent Events, and capabilities come
from a JSON file rather than Go code. See [docs/cli/serve.md](docs/cli/serve.md). A `Dockerfile` runs it as a sidecar container ([docs](docs/cli/serve.md#running-in-a-container)).

`agentloop doctor` reports the resolved endpoint and model, makes one
real request to confirm the endpoint answers (`--offline` skips it), and
lists the project instructions and skills it found in the workspace.

Sessions are durable. Every run is recorded in a SQLite database, so
`--session <id>` extends a conversation across separate invocations and
`--continue` picks up the most recent one:

```sh
agentloop run --session review "read the diff and tell me what changed"
agentloop run --continue "now check the tests cover it"

agentloop sessions ls
agentloop sessions show review
agentloop sessions rm review
```

The database lives at `$AGENTLOOP_DB`, else `$XDG_DATA_HOME/agentloop/`,
else the platform's per-user application directory — `--db` overrides
all three. `--ephemeral` runs against in-memory stores instead and
writes nothing, for a turn that should leave no trace.

### The workspace

`--cwd` (default: the current directory) is the project the agent reads
and edits. It gets `readFile`, `readFiles`, `writeFile`, `editFile`, `listDir`,
`glob`, and `grep`, all resolved through an `os.Root` handle — so `..`,
an absolute path, and a symlink pointing outside are refused by the
runtime rather than by path arithmetic that has to be got right. `.git`
is never walked: not source, frequently enormous, and its config can
hold credentials.

Reads are ungated. Writes and edits are not: they are denied by the
default policy and become a permission prompt naming the file. A read
confined to the workspace cannot reach anything you did not point the
agent at, while a prompt per file would train you to approve without
reading — the mutations are where the consequence is.

`editFile` requires its target text to appear exactly once, and refuses
the edit otherwise rather than guessing. A file that exists has to be read
in this run before it is changed, so nothing is overwritten unseen. An
`answer()` given after a change no command has seen goes back once, naming
the files. `--no-network` removes `fetch`
and `require('http')` entirely, for a tree whose contents should not be
able to leave the machine.

### Running commands

`exec(argv)` runs a command and returns `{stdout, stderr, code, timedOut}`.
A non-zero exit is a *result*, not an error — a failing build is the
information the agent asked for:

```js
const r = exec(["go", "test", "./..."]);
if (r.code !== 0) log(r.stderr);
```

Every call is asked about, showing the full command, because the
arguments are most of what there is to judge. `--allow-exec go,git`
pre-approves by command name, which is the difference between "this
agent may run the build" and "this agent may run anything".
`--no-exec` removes the primitive entirely.

There is no shell: argv is an array, so a model-authored string never
becomes a command line. `--dangerously-allow-shell` opts back in. Note
that this is a convenience, not a boundary — an agent can still ask to
run `["sh", "-c", "…"]`, and the approval prompt showing the whole
command is what actually stands between that and running.

The child gets an allowlisted environment — `PATH`, `HOME`, locale and
little else — so the agent's own API key is absent by construction
rather than by remembering to strip it. Output is capped per stream and
truncated with a marker. A command that outlives its timeout is killed
along with everything it spawned, so a build tool cannot leave its
compiler running.

Unlike the workspace primitives, `exec` is **not confined to `--cwd`**.
Once another program is running it has the full privileges of the user
running the agent, and `os.Root` has no say in it. What bounds this is
the permission prompt and your judgement about which commands to allow.

### Permission prompts

Capabilities that need permission — a `fetch` to a domain the policy has
not already allowed, or a change to a file — ask at the terminal:

```
Allow the agent to access example.com? [y/N]
Allow the agent to modify src/main.go? [y/N]
```

`--approve` decides how those are answered: `prompt` asks, `auto`
approves without asking, `deny` refuses without asking. The default
depends on whether anyone is there to answer — `prompt` at a terminal,
`deny` otherwise — so an unattended run fails closed rather than
blocking forever on an answer nobody will give. Asking for `--approve
prompt` with stdin redirected is an error rather than a silent
downgrade.

An approval is remembered for the rest of the session, including across
invocations, so resuming does not re-ask. A refusal holds for the rest
of that invocation — the loop re-runs a turn that threw, and re-asking
on every retry is how you get trained to hit `y` without reading — but
is never persisted, so a later run is free to allow what an earlier one
declined. `agentloop sessions show <id>` lists what a session has
approved and `agentloop sessions revoke <id>` forgets it.

Underneath, the CLI answers approvals and `ask()` on the loop's suspend
path (see *Waiting without a goroutine*): the script stops at the call, the
prompt is put to you, and the script runs again from the top with its
earlier calls replayed from a cache, so a write you approved happens once.
`sessions show` lists the `suspend` and `resume` steps; `--json` streams
them as events. The CLI does not register `sandbox.SleepPack`, so a script
has no `sleep()`; `serve` keeps its blocking approval broker.

A question is not a permission. The agent can also `ask()` you something
— a yes/no, a choice, a line of text — and the answer goes back into its
script. Those arrive at the same terminal but are never remembered: a
yes to "archive the stale drafts?" is not a standing grant, is not
answered on your behalf next time, and does not appear in `sessions
show`. Under `--approve auto` or `deny` a question has no answer, so
`ask()` fails and the agent is told so.

[`examples/cli`](examples/cli) stays as the minimal library demo — one
`Run` call in 100 lines, which is the thing to read when embedding the
engine rather than running it.

## Contributing

[`AGENTS.md`](AGENTS.md) holds the conventions this codebase is written to —
what belongs in `sandbox` versus `ext`, which seams to reach for, and the
handful of behaviours that are load-bearing in ways the types do not show.
It is written for an agent working here, and is the fastest orientation for
a person too.

GitHub Actions builds every module and runs only the workflow engine's tests,
against a Postgres service (`.github/workflows/ci.yml`). Checks run locally
before every pull request:

```sh
gofmt -l .            # must print nothing
go vet ./...
go test -race ./...
# ext/mcp and examples/blocks-tabler are modules of their own:
(cd ext/mcp && go vet ./... && go test -race ./...)
(cd examples/blocks-tabler && go tool templ generate && git diff --exit-code -- . && go vet ./... && go test -race ./...)
# workflow is a module of its own and needs Postgres; its tests skip without it:
export WORKFLOW_TEST_DATABASE_URL='postgres://postgres:postgres@localhost:55432/postgres?sslmode=disable'
(cd workflow && go vet ./... && go test -race ./...)
```

There is no cross-compile in CI, so a build-tag mistake in the
platform-specific files (`ext/pack_exec_*.go`) is yours to catch:
`GOOS=windows go build ./...` before you push anything that touches them.

## Releasing

A release is an annotated tag on `main`. A `v*` tag is already a Go module
version: `go get` resolves it the moment it is pushed. Pushing it also runs
`.github/workflows/release.yml`, which has GoReleaser (`.goreleaser.yaml`)
build two CLIs for linux, darwin and windows: the stock `agentloop`
(`agentloop_<version>_<os>_<arch>`, from `./cmd/agentloop`) and the MCP-enabled
one (`agentloop-mcp_<version>_<os>_<arch>`, from `ext/mcp/cmd/agentloop`, built
against the core at the tag through `ext/mcp/go.work`). Both archives hold a
binary named `agentloop`, and both are attached to the GitHub release with
`checksums.txt`; the tag message is the release's header. `go install
github.com/mind-vm/thinking-core/ext/mcp/cmd/agentloop@latest` remains the
source route to the MCP build. The `browser/chrome/*`, `ext/mcp/*` and
`workflow/*` tags are ignored by GoReleaser and publish nothing.

**The tag message is the release's only explanation.** Its first line is
the version; everything after it is the reason the number moved, what an
upgrade costs, and what cannot be undone. `git log` says what moved; only
the tag says why. `git tag -a vX.Y.Z` with no `-m` opens an editor for it.

Three things will catch you:

- **A lightweight tag explains nothing.** `git tag vX.Y.Z` without `-a` is
  a valid version with no message behind it.
- **A version cannot be recalled.** `proxy.golang.org` caches a module
  version permanently, and pkg.go.dev reads the licence out of that cached
  zip; [ADR-0016](docs/adr/0016-mit-and-public.md) is what that costs when it
  goes wrong. A mistake is fixed by cutting the next patch, never by moving
  the tag.
- **`browser/chrome` is a separate module.** It carries its own
  `browser/chrome/vX.Y.Z` tags and its own `require` on this module. Tag it
  after the release its `require` names.
- **`ext/mcp` is a separate module too**, with `ext/mcp/vX.Y.Z` tags, and its
  `require` on this module must name a release that contains everything
  `ext/mcp` uses (`ext.MCPPack`, `cmd/agentloop/cli`). It has no `replace`,
  because a `replace` makes `go install .../ext/mcp/cmd/agentloop@vX` fail;
  `ext/mcp/go.work` (`use . ../..`) builds it against this repository's core
  for local work and CI instead, and `go install ...@version` ignores it. When
  `ext/mcp` needs core code that is not released yet, cut a core release
  first, raise the `require`, then tag `ext/mcp/vX.Y.Z` after that PR.
- **`workflow` is a separate module too**, with `workflow/vX.Y.Z` tags and
  `go 1.26.0` (River requires it). Until the core release it needs exists, its
  `require` on this module is a pseudo-version of `main`; raise it to a
  release before any `workflow/` tag, because a tag with a pseudo-version in
  `go.mod` cannot be recalled either. `workflow/go.work` (`use . ..`) builds it
  against this checkout, as for `ext/mcp`. Its tests need Postgres: run them
  with `WORKFLOW_TEST_DATABASE_URL` set (see Contributing); without it they
  skip.

## Extending

- **Custom capabilities** — a `Capability` is a name plus a `Build` func
  returning `[]sandbox.Pack`. Application-specific dependencies (a
  database handle, an accumulator, a broadcaster) should be closed over
  when the `Capability` is constructed rather than threaded through
  `BuildContext` — see `DefaultCapabilities` in `defaults.go` for the
  pattern.
- **Custom sandbox composition** — implement `agentloop.SandboxBuilder`
  yourself (its one method, `Build`) when your capability set varies per
  scope or session, e.g. pulled from a database per tenant.
- **Custom stores** — `SessionStore` and `StepStore` are small
  interfaces; back them with whatever persistence you already have.
  `agentloopmem` ships in-memory implementations to start from, and
  `agentlooptest.StepStoreContract` is a conformance harness to run
  against your own implementation as an acceptance gate.
- **History compaction** — by default a session's history is truncated
  to `Config.HistoryWindow` steps and the overflow is gone. Set
  `Config.Compactor` to fold that older stretch into a summary instead.
  `agentloop.SummarizingCompactor` is the batteries-included
  implementation: past `Trigger` messages it summarizes everything
  except the most recent `Keep` via an `llm.Client` (point it at a small,
  cheap model), and it never splits a script block from the execution
  result it produced. A session long enough to need compaction can be
  long enough to overflow the context of the call meant to fix that, so
  the transcript is summarized in **chunks** that each fit one call and
  the partial summaries are folded together until one remains —
  `SummarizingCompactor.Budget` (a `ContextBudget`, sized to the
  *summarizer's* window, not the loop's) is what sizes a chunk, and
  `MergePrompt` overrides the fold instruction. Nothing is discarded to
  make the transcript fit: a stretch a single-call summarizer would have
  elided is summarized like any other, and the only surviving elision is
  for one individual message too large for a whole call on its own. A
  242 KB transcript takes one call against a 128k window and 21 against
  a 4k one, where before it was a single oversized call the small model
  would reject. Raising `HistoryWindow` alongside it is how a
  session gets long-term memory — the prompt stays bounded by the
  compactor rather than by the window. Each compaction is persisted as
  a `summary` checkpoint step, so the next `Run` rehydrates from it
  rather than summarizing the same turns again — a long session pays for
  a summarization only when it has grown past `Trigger` since the last
  one, not on every `Run`. The covered steps stay in the trace; only
  what is replayed to the model changes. Compaction is best-effort — a
  failure emits a `warning` event and the run proceeds on the
  uncompacted history.
- **Token budget** — `HistoryWindow` and the compactor both count
  *messages*, which says nothing about how many *tokens* those messages
  occupy: the same 60-turn history is trivial against a frontier model
  and a hard overflow against a locally hosted one. Set
  `Config.ContextBudget` to bound each turn's prompt in tokens instead.
  `MaxTokens` is the window the model is actually served with (for a
  local runtime, the server's configured context size — llama.cpp's
  `--ctx-size`, Ollama's `num_ctx` — not the figure on the model card),
  and `Reserve` is what's held back for the completion (default
  `MaxTokens/8`, clamped to `[512, 4096]`); the reserve is also sent as
  the request's output cap, so a long answer can't overrun the room made
  for it. The zero value is disabled, so adding a budget changes nothing
  until `MaxTokens` is set.

  The trim runs immediately before each request — after compaction,
  after stale-code elision, and after this run's own turns have grown
  the history, which is the only point where the real size is knowable.
  The system prompt and the current turn are never dropped; the oldest
  conversational turns go first, an execution result is never stranded
  from the script block that produced it, and a marker tells the model
  how many turns are gone so it doesn't quietly assume what they
  contained. Every trim emits a `budget_trimmed` event and every turn
  span carries `agentloop.budget.estimated_tokens` against
  `agentloop.budget.allowance`, so headroom is observable before a
  session starts losing history. Sizing uses a crude bytes/4 estimate by
  default — supply `ContextBudget.Estimate` to plug in a real tokenizer
  and fill the window tighter.

  This is a backstop, not a replacement for compaction: the compactor
  preserves meaning, the budget only guarantees the request is sendable.
  Configure both.
- **Small-model profile** — a model's context window sets four limits
  this package exposes as separate knobs in three different units:
  `ContextBudget` in tokens, `HistoryWindow` in steps, the compactor's
  `Trigger`/`Keep` in messages, log output in bytes. Every default
  assumes a frontier model, so against an 8k local model they are wrong
  by an order of magnitude — and fixing that by hand means four unit
  conversions from one number you already know.
  `agentloop.ProfileFor(window)` is that number expanded:

  ```go
  p := agentloop.ProfileFor(8192)
  docs, _ := projectctx.Loader{InlineBytes: p.ProjectInlineBytes}.Load(cwd)
  cfg := agentloop.Config{
      LLM: client, Sessions: sessions, Steps: steps,
      SandboxBuilder: &agentloop.DefaultSandboxBuilder{
          Capabilities: caps,
          MaxLogBytes:  p.MaxLogBytes,
      },
      Compactor: &agentloop.SummarizingCompactor{LLM: client},
  }
  p.Apply(&cfg) // ContextBudget, HistoryWindow, and the compactor's knobs
  ```

  | window | history | trigger/keep | log bytes | AGENTS.md inline |
  |---|---|---|---|---|
  | 4k | 42 | 14/4 | 1,792 | 1,792 |
  | 8k | 84 | 28/9 | 3,584 | 3,584 |
  | 32k | 180 | 60/20 | 14,336 | 4,096 |
  | 128k+ | 180 | 60/20 | 16,384 | 4,096 |

  At a large window it lands on the package defaults, so adopting it
  changes nothing for a hosted model. `ProfileFor(0)` returns a zero
  `Profile` whose `Apply` is a no-op — "I don't know the window"
  degrades to the defaults rather than to a guess. It is a starting
  point, not a constraint: read the fields and override what your
  workload justifies. `Apply` leaves a custom `Compactor` alone (its
  knobs are its own) and never touches the sandbox builder or the
  project-instruction loader, which are separate objects you construct.

  The remaining lever it can't pull for you is **how many packs you
  register**: `DefaultCapabilities` costs ~1,300 prompt tokens of
  `declare` lines on every turn, and the `ext/` packs (especially
  OpenAPI-generated ones) add more. On a small window, dropping
  capabilities a given agent never uses is often the largest single
  saving available — `DefaultSandboxBuilder.EnabledCapabilities` is the
  per-session allowlist for that.
- **Project instructions** — `projectctx.Load(cwd)` walks from the
  repository root down to `cwd` collecting `AGENTS.md` files (general
  first, most specific last), and `projectctx.Render(docs)` turns them
  into a `## Project instructions` section to pass as
  `RunRequest.Context` — see `examples/cli`. Repository files must
  resolve inside the root even after symlinks and are read through an
  `os.Root`, so a symlinked `AGENTS.md` can't pull in a file from
  outside the project. `Load` returns any docs that read cleanly
  *alongside* its error, so one unreadable file warns rather than
  denying the run its remaining context. Unlike the CLI convention this
  came from, no user-global file is read unless you ask for one
  (`Loader{GlobalDir: ...}`) — a library shouldn't reach into `$HOME` on
  its own.

  `Render` inlines every file in full, which is a *standing* cost —
  these ride in the prompt of every turn of every run, whether or not
  the turn touches anything they cover. `projectctx.RenderCatalog(docs)`
  plus `projectctx.Capabilities(docs)` is the retrieval alternative: the
  prompt carries each file's opening section (`Loader.InlineBytes`,
  4 KB by default, cut at a paragraph boundary and never left dangling
  on a heading), and the model pulls the rest with `projectGet(name)`
  when it needs it — `projectList()` reports each file's size and
  whether the prompt already has all of it. A typical page-or-two
  AGENTS.md rides along whole and nothing changes; a 36 KB one drops
  from ~9,300 to ~1,200 prompt tokens per turn, with nothing lost —
  unlike `MaxBytes` truncation, the tail stays reachable. The two are
  alternatives, not a pair: `RenderCatalog` writes pointers to
  `projectGet`, so wire the capabilities alongside it. See
  `examples/cli`.
- **Project skills** — `skills.Load(cwd)` reads
  `<root>/.agentloop/skills/<name>/SKILL.md` (directory configurable) and
  `skills.Capabilities(sk)` turns them into capabilities to append to
  the slice a `DefaultSandboxBuilder` gets — see `examples/cli`. Each
  skill contributes ONE line to the system prompt (name, description,
  and how to fetch it); the instructions themselves arrive only when the
  model calls `skillGet(name)`, which is what keeps a big skill library
  cheap. One capability per skill, so
  `DefaultSandboxBuilder.EnabledCapabilities` can switch a skill on per
  session. Names that would shadow a built-in (`fetch`, `http`, `require`,
  …) are rejected: pack help entries merge by name, so such a skill would
  otherwise replace that primitive's own documentation.
- **Policy** — implement `sandbox.Policy` to decide every host-function
  call (`fetch`, `writeFile`, `ai`, or your own): `Decide` sees the call's
  name, `Class` (read, compute, write, external, irreversible), arguments
  and targets, and answers Allow, Deny, or Approve — ask a person, whose
  answer the gate remembers per session in a `GrantStore`. A pack binds a
  function with `Sandbox.Func`, or lists it in `Pack.Funcs`; there is no
  other way to expose Go to a script. `sandbox.DefaultPolicy` is a
  conservative default (side effects ask, private-network URLs ask);
  `sandbox.AllowAll` is the explicit fail-open escape hatch.
  `DefaultSandboxBuilder.Gate` says who can be asked and where approvals
  are kept, and may cap calls and result sizes per script.
- **Human in the loop** — `sandbox.InputPack(requester)` gives the agent
  `ask()`: a confirm, choice or text question the script blocks on, or
  `type: "questions"` — one to four multiple-choice questions (options
  with descriptions, multi-select, an optional free-text answer) the user
  steps through and answers in one reply. That reply is checked against
  the options offered before the script sees it, whatever transport
  carried it. It is
  not in `DefaultCapabilities`, because nothing generic knows whether
  there is a human or how to reach one — wrap it in a `Capability` that
  closes over your transport, as `cmd/agentloop` does over the terminal.
  The `InputRequester` it takes is the same one `FetchPack` uses for
  domain approvals. A nil requester documents `ask()` and errors when it
  is called, so an unattended run fails in the script, where the model
  can plan around it, rather than in the parser.
- **Optional extension packs** — `ext.EmailPack`, `ext.SecretPack`,
  `ext.SearchPack`, and `ext.StoresPack` are common but not universal, so
  they live outside `sandbox` and aren't in `DefaultCapabilities`. Wrap
  one in a `Capability` that closes over your own backend and add it to
  the slice passed to `DefaultSandboxBuilder`. `sendEmail` and `secret`
  are already in `DefaultPolicy`'s side-effect list, so they're denied
  until granted via `DefaultPolicy.AllowTools`.
- **Show results as render blocks** — `ext.BlocksPack(ext.BlocksOptions{})`
  lets a script emit markdown, tables, charts and KPI panels while it
  works. Each is a `sandbox.EventBlock` whose `Summary` is the block type
  and whose `Payload` is the spec; `agentrun` delivers it as a
  `sandbox_event` with `args.kind == "block"`, and the client draws it.
  The shapes are the ones process-mining's Mantine console renders.
  `Guidance` replaces the opening instruction, so an application can name
  where its numbers come from.
  `examples/blocks` is a runnable demo: the pack behind an `agentrun`
  SSE endpoint and a Mantine page that draws each block as it arrives.
  `examples/blocks-tabler` draws the same blocks on the server instead:
  each one is rendered to a Tabler HTML fragment with
  [tabler-templ](https://github.com/mind-vm/tabler-templ) and streamed,
  so the page needs no Node and no build. It is its own Go module
  (`cd examples/blocks-tabler && go run .`), which keeps templ out of the
  core's dependencies.
- **Generate a skill from an OpenAPI spec** — `ext.OpenAPIPack(spec, cfg)`
  turns an OpenAPI 3 document into a `require()`-able skill: one JS
  function per operation, named after its `operationId` (or derived from
  the method + path when it has none), taking a single `params` object
  (`params.<name>` per path/query parameter, `params.body` for the
  request body) and returning `{status, body, headers}` — the same shape
  `fetch()`/`require('http')` already return. Generated functions call
  the sandbox's own internal HTTP primitive, not a new client, so every
  call is still policy-gated exactly like `fetch()` already is, and
  `require(<skill name>)` is gated by that name like any other skill.
  `cfg.Headers` is the whole auth story (a static header map — bearer
  token, API key — applied to every call); OpenAPI `securitySchemes`
  aren't interpreted. The generated `Pack`'s `Prompt` is one short line
  (API name, operation count, a pointer to `skillGet`/`require`) rather
  than the full surface — a spec can have far more operations than are
  worth inlining into every turn. The full docs, returned by
  `skillGet(<skill name>)` on demand, are TypeScript ambient
  declarations — `declare function getPetById(params: { petId: string;
  verbose?: boolean }): { status: number; body: string; headers:
  Record<string, string> };` — in the same style the core packs' own
  `Prompt` fields already use, so a generated skill's API reads the
  same way a built-in one does:

  ```go
  spec, err := openapi3.NewLoader().LoadFromFile("petstore.yaml")
  pack, err := ext.OpenAPIPack(spec, ext.OpenAPIConfig{
      Headers: map[string]string{"Authorization": "Bearer " + apiKey},
  })
  caps = append(caps, agentloop.Capability{
      Name: pack.Name,
      Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) { return []sandbox.Pack{pack}, nil },
  })
  ```

- **Session-scoped sandbox reuse** — `agentloop.New`'s default is a
  fresh sandbox per `Run` (`sandbox.New()` builds a whole `goja.Runtime`
  and re-registers every pack from scratch every time). Wrap your
  `SandboxBuilder` in `pool.New` to reuse one sandbox per session across
  every `Run` instead:

  ```go
  builder := pool.New(&agentloop.DefaultSandboxBuilder{Capabilities: caps}, pool.Options{
      IdleTimeout: 30 * time.Minute, // evict a session's sandbox after this much idle time
  })
  defer builder.Close()

  loop := agentloop.New(agentloop.Config{
      // ...
      SandboxBuilder: builder,
  })
  ```

  This isn't just a cache wrapper — a `Capability`'s `Build` closes over
  `BuildContext.Ctx` once (see `DefaultCapabilities` in `defaults.go`),
  so a naively cached sandbox would keep using the *first* Run's
  context — including its cancellation — forever. `pool.SandboxPool`
  gives the delegate builder a swappable context instead, and swaps in
  each Run's real context before handing the sandbox back. It also
  serializes concurrent Runs for one session: a `goja.Runtime` isn't
  safe for concurrent use, so a second Run for a session already in
  flight blocks until the first releases the sandbox, rather than
  racing on it. See the `pool` package doc comment for both mechanisms
  in detail.
- **Distributed tracing (OpenTelemetry)** — `Config.TracerProvider`
  takes a [`trace.TracerProvider`](https://pkg.go.dev/go.opentelemetry.io/otel/trace#TracerProvider).
  Left unset, `Run` produces no spans (a no-op tracer, a few allocations
  and nothing else); set it to an OTel SDK `TracerProvider` — e.g.
  configured with an OTLP exporter pointed at a Jaeger collector — and
  every `Run` produces a span tree: one root `agentloop.run` span, with
  `agentloop.sandbox_build` and one `agentloop.turn` per LLM round-trip
  as children, each turn's own `agentloop.llm_call` and (when the model
  emits JS) `agentloop.execute_js` nested under it. Only
  `go.opentelemetry.io/otel/trace` (the stable, SDK-free API package) is
  an agentloop dependency — the SDK, exporter, and Jaeger wiring are
  entirely the application's to choose:

  ```go
  loop := agentloop.New(agentloop.Config{
      // ...
      TracerProvider: myOTelSDKTracerProvider, // e.g. wired to an OTLP/Jaeger exporter
  })
  ```

A capability whose `Build` fails is logged and skipped (a `warning`
sandbox event, not an aborted session) — one flaky capability shouldn't
deny the user their turn.

## Evaluating agent quality

`eval.Service` runs a `Suite` of `Case`s — each an input plus judge
criteria — through an `agentloop.Loop`, has a judge `llm.Client` score
every response 0–10, and persists the run:

```go
store := evalmem.New() // or your own eval.Store
svc := eval.NewService(store, loop, judgeClient, nil) // last arg: optional *redact.Redactor

suite, _ := svc.CreateSuite(ctx, "arithmetic", "" /* judge model, empty = client default */)
svc.AddCase(ctx, suite.ID, "sums", "What's 2+2?", "must say 4", 7, nil)

run, err := svc.RunSuite(ctx, suite.ID)
// run.Summary.Passed / .Failed; run.Results[i].{Response,Score,Rationale,Passed}
```

`agentloop.Loop`'s `Run(ctx, RunRequest) (RunResult, error)` already has
exactly the shape an eval-harness runner needs (`RunResult.FinalText` is
the response to judge), so `Service` takes a `Loop` directly rather than
some separate runner interface. Each case gets its own fresh, never
reused session ID — `agentloop.SessionStore.Get` is documented to
auto-create a shell for an unknown ID, so `RunSuite` needs no separate
session-provisioning step.

A `Case` can carry either a single `Criteria` string + `PassThreshold`
(the legacy path), or a per-criterion `CriteriaItems` rubric — when
set, the judge scores each item separately and the case passes only
when *every* item clears its own `MinScore`, with the overall `Score`
reported as the average. A case that errors (agent failure or judge
failure) records the error inline on that case's result rather than
aborting the suite — `RunSuite` always finishes and returns a `Run`.

`evalmem.InMemoryStore` implements `eval.Store` for local dev and CI;
back a real deployment with whatever persistence you already have.

## Redacting secrets from observability

`redact.Redactor` holds a small ordered list of (secret value,
placeholder) pairs and strips every occurrence out of text or bytes —
build one with `redact.FromSecrets(map[string]string{"api_key": key, ...})`
over whatever values a session's capabilities can return. A nil
`*Redactor` is a safe pass-through everywhere it's used, so this is
entirely opt-in.

Two places take one:

- **`Config.Redactor`** — applied to every RunEvent (`Content` and
  `Args`, before `OnEvent` sees it), `RunResult.FinalText`, persisted
  `RunStep.Content`, and error messages recorded on a span. The
  defense-in-depth case: a script does `log(secret("API_KEY"))`, or a
  `fetch()` response happens to echo a credential back, and that value
  would otherwise land in whatever `OnEvent` forwards to, the
  persisted trace, or a trace backend. One trade-off: setting this
  suppresses `"response_chunk"` and `"script_chunk"` events (live token-by-token
  streaming), because a secret can split across two chunk boundaries
  with neither chunk containing the whole value to redact against —
  the complete, redacted text still arrives via the terminal
  `"response"` event.
- **`eval.NewService`'s 4th argument** — applied to the agent's
  response before it reaches the judge's prompt (a third-party LLM
  call) or gets persisted in `CaseResult.Response`. An eval case
  exercises the same capabilities production traffic does, so without
  this a case that happens to trigger a credential-bearing response
  would send it on to the judge and store it in the run.

## Waiting without a goroutine

A call that must wait for a person or for time — an approval, `ask()` with
`sandbox.SuspendForInput()`, `sleep()` from `sandbox.SleepPack()` — can
suspend the script instead of blocking: `sandbox.SuspendingApprovals()`
turns an approval into a suspension, and the script is stopped at that call
(uncatchably; its `finally` blocks do not run). The loop writes a `suspend`
step and returns `OutcomeSuspended`. When the answer is in, `Step` takes a
`StepRequest.Resume`, writes a `resume` step and runs the stored script
again from the top; every gated call before the waiting one is answered
from `Config.CallCache`, keyed by (session, step Seq, call index), so
nothing happens twice. `Run` does this in-process through `Config.Resolver`
(`agentloop.ResolveSleep` handles sleeps; with no Resolver an approval ends
the run `suspended` with `ErrRunSuspended`). A denied approval is a
catchable error in the script, carrying the reason. Suspend and resume steps
never reach the prompt. `SleepPack` is opt-in so the core prompt stays
minimal.

A host that writes the script itself starts a *program run* with
`StepRequest{Message, Script}`: the model is never asked, the run ends with
one `response` (the `answer()` text) or `error` step, and it suspends and
resumes like any other. `sandbox.SuspendEvent` is the wait for something the
host delivers (a child run's output, a signal); it is answered with
`ResumeDelivered` and a `Value`, which stays in the resume step's `ToolArgs`
and never in its content, because stores read that content as human text. See
[ADR-0027](docs/adr/0027-a-workflow-is-a-program-run-of-the-agent-loop.md).

## Reasoning models and thought signatures

Gemini 3 attaches an opaque `thought_signature` to every reply and needs
it back on later turns. Without it the model loses its reasoning thread
and, a few turns into a session, replies with nothing or with a call to a
function it was never offered. OpenAI-compatible proxies built on LiteLLM
(Eden among them) carry the signatures in `provider_specific_fields`.
agentloop keeps them:

- `llm.CompletionResponse.ThoughtSignatures` holds them, streamed or not.
- The loop puts them on the assistant `llm.Message`, and the OpenAI
  client sends them back in `provider_specific_fields`, on assistant
  messages only.
- They are persisted in the step's `ToolArgs`, so a later `Run`
  rehydrates them, and stale-code elision keeps them when it replaces an
  old script's body.

A host that sends no signatures sees no change. The measurement behind
this is in `labs/codeloop/docs/findings.md` (2026-10-02): with the
signatures dropped, replayed requests came back empty 7 times in 8; sent
back, 8 times in 8 they came back as scripts.

## Known limitations

This is a synchronous, single-process design, not a durable workflow
engine:

- **Durable execution is the host's job.** `Loop.Step` advances a run one
  phase at a time and a suspended script waits in the step log, so a host
  can resume across a restart. `Run` itself lives in one goroutine; a
  restart mid-`Run` kills it, and nothing resumes automatically. A host
  that builds a new `Loop` per `Step` must share `Config.CallCache`, or a
  resumed script repeats the calls it made before it waited.
- **Everything inside a turn is synchronous**, including I/O — no
  `Promise`/`async`/`.then()` in the sandbox (goja parses them but has
  no event loop, so continuations silently never run; the system prompt
  warns the model off this).
- **Process-level isolation only.** goja is memory-safe and
  interruptible (the exec timeout and a cancelled `Run` context both
  interrupt a running script, long built-ins included), and a script that
  holds more than `sandbox.DefaultMemoryLimit` or nests too deep ends with an
  error (`Sandbox.SetMemoryLimit`, `DefaultSandboxBuilder.MemoryLimit`). But
  sandboxes share the host's heap and CPU: the process needs a multiple of the
  limit at its peak, and there is no share of the CPU per run.
- **State carry is bounded by bytes, not by the heap.**
  `Config.MaxStateBytes` (default 4 MiB, negative = unlimited) caps the
  JSON a turn may leave in `state`; over it the turn is a script error and
  the previous state is kept.
- **No built-in cost ceiling.** `MaxIterations` bounds turns and token
  usage is tracked, but there's no per-run or per-tenant token budget.

None of these are architectural dead ends — they're the natural next
layer (batched I/O primitives, resource quotas, budget
enforcement) to add on top if/when you need them.

## Design decisions

The load-bearing choices here — code-as-action, return-threading, stale-code
elision, the synchronous goja runtime, the context-economy layers — are recorded
with their reasoning and their price in [`docs/adr`](docs/adr). Start with the
[index](docs/adr/README.md); the *What would change our mind* section of each
record is where it says what would make it wrong.

## License

MIT — see [LICENSE](LICENSE) and [ADR-0016](docs/adr/0016-mit-and-public.md).
