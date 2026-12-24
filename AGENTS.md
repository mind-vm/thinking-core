# Working in thinking-core

A Go engine for LLM agents that think by writing JavaScript. The README's
package list is the map; this file is the part the code does not tell you.

## Comment the why

Every comment here explains a reason, a trade-off, or a consequence — never
what the next line does. Match that. A comment that survives is one that
would stop someone from "simplifying" the code back into a bug.

## The core cannot touch the host

`sandbox` has no filesystem or process access, and that absence is a feature
people rely on. Anything reaching the host — files, commands, mail, secrets —
belongs in `ext`, where a library user opts into it deliberately. Keep
`sandbox` dependency-light too.

`ext` packs take a callback or a small interface, never a concrete backend,
so the package itself stays free of any mail, search, or database
dependency. `Capability` closes over what it needs when it is constructed
rather than threading it through `BuildContext`.

## Seams

`Policy`, `Approvals`, `GrantStore`, `InputRequester`, `SessionStore`, `StepStore`,
`SandboxBuilder`, `Compactor`, `Redactor`, `Language` — small interfaces an application
replaces. When you add behaviour that an application might reasonably want
to own, add a seam rather than a config flag.

A new store implementation earns its keep by passing
`agentlooptest.StepStoreContract` and `SessionStoreContract`. Write the
contract assertion before the implementation.

## Deny, then ask

Every function a script can call is bound with `Sandbox.Func` (or listed in
`Pack.Funcs`), and the gate wrapped around it does the rest, in one order: the
spec's `Validate`, then the `Policy`, then — when the policy says `Approve` —
the person, then the handler. A pack never checks the policy or asks the user
itself, and it must give each function a `Class`; `TestEveryPackFunctionIsGated`
fails on a Go function bound any other way. What a pack owns is what only it
knows: its arguments (`Validate`, before anyone is asked, so nobody approves a
call that was going to fail), where a call is headed (`Targets`), and what one
yes covers (`GrantName`, `GrantKey`) — see `ext.WorkspacePack` for the shape.

A simulated run (ADR-0025) answers only the handler stage; `Validate`, the
policy and the approval stay real. So every non-Compute function states exactly
one of `Simulate` or `NoSimulation` with a concrete reason (`SimulationGaps`
checks it; run it over your own packs). A `Simulate` never reaches the world:
no host file, network, clock or process, only the `SimState` it is given. A
`Validate` that reads the world (a file, a command on the PATH) reads
`c.Simulated()` instead when that is non-nil. A simulated result is cached like
a real one, so a `Simulate`'s mutation happens once per call; but a Sensitive
non-Write call is not cached, so its `Simulate` must be idempotent. A Compute
function that reaches outside the sandbox (`ai` spends money and sends data
out) declares `NoSimulation` too: Compute runs real in a simulation by default,
and the declaration is what takes it off that default. A function that reads
through a driver (`browser.ask`) is `Read`, not Compute, for the same reason.

A shadow run (`Simulation.Shadow` set) reads production for real, so it is the
one place a simulation runs a Read or External handler, and only one the pack
declared: `FuncSpec.Shadow` is a reason that names what is read and that it
leaves nothing behind (no receipt, seen mark, audit entry, quota). The default
is empty, simulated; `Simulation.Real` can only narrow that, never free a Read.
An External also needs every target to pass `Shadow.Reach`, per call. Do not
declare it on a function whose backend you do not own: the host vouches for
that with `DeclareShadow`. A new Read or External function must be added to
`TestShadowStanceOfBuiltinPacks` with its answer.

A policy's `Approve` reason is for the model: it is the error the script gets
when nobody can be asked.

Errors reaching the model say what to do next: `editFile` reports the match
count and suggests more context, `exec` names the whole command it wants to
run. A refusal costs the agent one turn; a wrong file costs a wrong answer it
believes in.

## What will bite you

- **The store assigns `RunStep.Seq`, not the loop.** `Append` returns it and
  ignores any Seq the caller set. It replaced a loop-derived `StepIndex` that
  repeated once a session outgrew its history window — and a compaction
  checkpoint naming such an index hid the wrong steps. Nothing positional the
  loop computes may name a step.
- **Every message in a prompt must come from a step.** Counters (retries,
  iterations, the last script error, answer corrections) are derived from the
  run's steps in `agentloop/runlog.go`, never kept in a closure: a run is
  resumed by any process through `Loop.Step`, and a variable only the first
  process had would silently change what the model sees. When the loop needs
  a new in-run message or counter, give it a step (or a field of an existing
  step's `ToolArgs`) and let `agentloop/prompt_golden_test.go` prove the
  prompt did not move. `Act` also runs the *stored* script, so it is
  at-least-once: a crash between a script running and its result being stored
  runs it again.
- **`LastN` must return oldest-first, by Seq.** The loop replays it straight
  into the context window.
- **goja maps values by Go field name, not `json` tag.** A pack returning a
  struct surfaces `{Name}`, not `{name}`. Use `map[string]any` at the
  boundary and keep the documented interface true.
- **A nil slice reaches JS as `null`.** Return initialised empty slices, or
  `.length` throws.
- **A pack's `Prompt` is the model's entire interface** to that pack.
  TypeScript `declare` lines, because the model recognises the shape. If the
  prompt and the code disagree, the model believes the prompt.
- **`fetch` lowercases response header keys**, web-style, so a script
  indexing them by the name the server sent reads `undefined`.
- **`parseUrl` returns `null`, never throws**, for anything without a host —
  including an absolute path like `/a/b`.
- **A suspended script runs again from the top.** Approval, `ask()` and
  `sleep()` stop the script at the call (uncatchably) and re-run it later.
  Gated calls before the waiting one replay from `CallCache`, keyed by
  (session, `Seq`, call `Index`); only `finally` blocks and unguarded globals
  run twice, and `finally` does not run at the suspension itself.
- **A handler that panics with a goja value never reaches the cache.** After
  a side effect has happened a pack must return an error, not throw a goja
  value, or the re-run does it again.
- **A forgotten call record is evidence, not a superseded one.** `Forget`
  only marks rows, and a script that ends forgets all of its own, so every
  ended instance has nothing but forgotten rows. A replacement overwrites the
  row under the same key. Anything that asks "what did this run do" (the shadow
  diff's real side, replay) reads them with `Calls.RecordOf`; `ForScript`'s
  live-only view is for judging a waiting instance, as migration does.
- **A host that builds a new `Loop` per `Step` must share `Config.CallCache`.**
  With a fresh cache the calls before the wait re-execute. For the same reason
  pack-local state is lost on a cache hit in a new process (the handler is
  skipped): do not make a call's correctness depend on an earlier handler
  having run in this process.

## Verify by running it

Every real bug found in this repo lately was found by executing something,
not by reading it: SQLite refusing a concurrent open, `/dev/null` passing a
character-device test for a terminal, goja ignoring `json` tags. Reading
confirmed the wrong answer each time.

Drive the CLI end to end against a scripted OpenAI-wire endpoint — a small
HTTP server returning canned SSE frames is enough to exercise the whole loop
with no API key. Use `expect` when a terminal is needed.

## Before you finish

`gofmt -l .`, `go vet ./...`, and `go test -race ./...` all clean — that is
what runs locally before a PR (CI builds, and tests only `workflow`; the full list is in
README, Contributing). Cross-compile if you touched anything platform-specific; the
build tags in `ext/pack_exec_*.go` are invisible to a host-only build.

Cutting a release is not one of these steps, and it has rules the tooling
will not remind you of — chiefly that the annotated tag message is the only
explanation a version gets, and that a published version cannot be taken
back. They are in [Releasing](README.md#releasing); read it before you tag,
not after.
