# workflow

A durable workflow engine for agent runs, built on
[River](https://riverqueue.com) and Postgres. A module of its own
(`github.com/mind-vm/thinking-core/workflow`, Go 1.26) so the core and
`ext` never depend on either.

Status: early. `pgstore` is the Postgres implementation of the core's store
seams (step log, sessions, grants, call cache), with a buffered `Phase` the
engine flushes in its own commit transaction. `migrate` applies River's schema and this module's;
`internal/pgtest` gives each test its own migrated database;
`internal/fakellm` is a scripted OpenAI-wire endpoint for driving the loop
without an API key.

## Running it

One binary, `cmd/workflow`. Postgres is the only state; the model is any
OpenAI-wire endpoint, configured the way `agentloop` is (`OPENAI_API_KEY`,
`OPENAI_BASE_URL`, `OPENAI_CHAT_MODEL`, `OPENAI_MAX_RETRIES`).

```sh
docker compose -f deploy/compose.yaml up --build     # Postgres + `serve --role=server` + a worker (mem_limit 1g)

export WORKFLOW_DATABASE_URL='postgres://postgres:postgres@localhost:5432/workflow?sslmode=disable'
go run ./cmd/workflow tenant create --name acme       # prints id and token, once
go run ./cmd/workflow definition put --tenant <id> --file def.json
```

`def.json` is the body of `PUT /v1/definitions/{id}` plus the id:
`{"id": "support", "model": "gpt-4o-mini", "system_prompt": "...", "packs": []}`.
The stock binary registers no capabilities beyond the core's defaults:
anything that reaches the host is something a program embedding the engine
opts into through `Options.Capabilities`, not something a database row can
switch on. `cli.Run` takes those as `cli.Options`, which is how
`cmd/workflow/internal/e2ebin` adds two counting packs for the tests.

`docker build -f workflow/Dockerfile .` from the repository root builds the
image (the root is the context because `go.work` builds against the core
beside it).

| Command | Does |
| --- | --- |
| `migrate` | applies River's schema and this module's; idempotent, safe to run concurrently |
| `serve --role=all\|server\|worker --listen :8080` | `all` is the default; `serve` migrates first unless `--migrate=false` |
| `serve --mcp [--mcp-allowed-origins a,b]` | also serve the MCP tools at `/v1/mcp` for roles `all` and `server`, off by default (`WORKFLOW_MCP_HTTP=1`); one principal per bearer token, session bound to the token, tiers per session with `?tools=`; see [docs/cli/mcp.md](../docs/cli/mcp.md) |
| `serve --ui` | also serve the browser editor at `/ui/` for roles `all` and `server`, off by default (`WORKFLOW_UI=1`); static files under a strict CSP, sign-in with a pasted bearer token kept in `sessionStorage`; see [ui/README.md](ui/README.md) and ADR-0039 |
| `tenant create --name N` | creates a tenant; the token goes to stdout once and only its hash is stored |
| `tenant shadow-budget --tenant ID (--micros N \| --clear)` | sets what the tenant's shadow runs may spend on a real model each month; unset, every shadow run is refused |
| `tenant probe-budget --tenant ID (--micros N \| --clear)` | sets what the tenant's server-side model probes may spend each month, apart from the shadow budget; unset, every probe is refused |
| `shadow --tenant ID --scenario F [--definition F] [--instance ID]... \| [--since 24h --until T --limit N] [--wait 60s] [--out F]` | replays real instances through a scenario with a `shadow:` block on the real model (needs a worker); report JSON on stdout, one line per run on stderr |
| `replay --tenant ID (--scenario F \| --workflow ID[@V]) [--definition F] [--instance ID]... \| [--since 24h --until T --limit N] [--wait 60s] [--out F] [--export DIR]` | runs a workflow again over ended instances, answered from what each recorded, with no model and no real system (needs a worker); report JSON on stdout (or `--out`, mode 0600), one line per run on stderr saying whether it matches the record or where it leaves it; `--export DIR` also writes each run as a scenario file `DIR/case-<instance>.yaml` (the directory 0700, the files 0600; production data, redacted); exits 0 when every run matches the record, 1 when a run left it or failed, 2 for usage, 3 for an engine error or when `--wait` ran out |
| `definition put --tenant ID --file F` | publishes a new version (an agent, or a workflow: `kind`, `code_file`, `agents`) |
| `triggers list --tenant ID --definition X` | a workflow's cron triggers: next slot, source version and the last runs |
| `triggers next --tenant ID --definition X [-n 5]` or `--file F` | the next times each cron trigger fires, so a schedule can be read before it runs (offline with `--file`) |
| `check --file F` | checks a workflow definition offline, without a database |

**Roles.** `server` serves the API and inserts jobs but works none, so it
needs no model credentials. **It does not run the periodic agent sweep**: the
sweep (which re-queues agents whose job was lost and wakes sleepers that
missed their timer) is a River periodic job, and only a client with workers
has a leader to run it. A deployment of `server` processes alone therefore
advances nothing, and one without a `worker` or `all` process never recovers
an orphaned agent. `worker` serves no HTTP. SIGTERM stops fetching jobs and
lets running phases finish for `--shutdown-timeout`, then cancels them; a
cancelled phase returns to the queue without costing an attempt, and a process
that is killed outright leaves the same state for the next worker to pick up.

**Crashes.** A worker that dies mid-phase commits nothing for that phase. Its
job stays `running` in River until the rescuer, which runs every 30 s on the
leader, finds it older than `RescueStuckJobsAfter` and queues it again; the
sweep cannot help sooner, because it treats a running job as live. River's
default for that horizon is an hour, so the engine sets it to
`JobTimeout` + 1 minute (`Options.RescueStuckJobsAfter`, `serve --rescue-after`;
it must exceed `JobTimeout`, or a job still inside its limits would be taken
and run twice). With the defaults a crash costs one phase plus about 11
minutes; lower `--job-timeout` (and `--phase-timeout`, `--phase-window`, which
it must exceed together) to shorten that. The re-run replays the stored script,
and calls that already finished are answered from the call cache, so their
handlers do not run again. Each rescue uses one of the job's five attempts.
`TestCrashMidPhaseE2E` kills a worker between a finished write and a call that
never returns, and checks the write ran once and the model was asked once.

**Approvals.** A yes covers the one call it was asked about, and nothing a
later script does: the next run's identical `send(...)` is asked again, as is a
second identical call in the same script. The exception is a function whose
grant is a host (every function under its grant name is `External`, as `fetch`
is), so a host approved once, or by `allowUrls`, stays approved for the agent.
MCP tools are not `External`, so each use of one is a fresh question.

**Script check.** Every phase vets a script before it runs
(`scriptcheck.Check`, parsed in the form the sandbox runs it): `eval`,
`Function` as a callee, `globalThis`, `.constructor` and `.__proto__` (also as a
literal computed key) and `this[...]` at the top of a script are refused with a
`script check:` result that says what to write instead, and nothing of that
script runs. It is a second line behind the sandbox's own stubs, not a proof:
a name assembled from pieces still meets the runtime.

**Poison agents.** A script that exhausts memory kills the worker running it
every time, and the sweep would hand the agent to the next worker forever.
So a phase is counted in (`agents.unfinished_phases`) before it runs and out
again on every way it leaves alive (a retry, a snooze, a fence, a shutdown);
a commit zeroes it. What is left is the number of times a worker died in this
agent's phases, and an agent that has done it more than `Options.MaxCrashes`
(default 3) times is failed, with that reason, instead of run a fourth time.
A worker also watches itself: with a memory limit (`serve --memory-limit`
bytes, or the container's cgroup `memory.max`) it sets Go's soft limit to 80%
and exits with status 3 at 90%, so the death is its own and the restart policy
(`deploy/compose.yaml` runs the worker as its own service with `mem_limit: 1g`)
brings it back.

## Effects

A script runs before its phase commits, so an ordinary handler that sends mail
can run twice: a worker that dies between the send and the commit, or a job
River hands to a second worker, repeats it. Register such a function as an
`Options.Effects` entry instead and it is delivered after the commit, by its
own River job, and only if the phase committed:

```go
Effects: map[string]workflow.Effect{"notify": {
    Class:   sandbox.Irreversible,
    Prompt:  "declare function notify(to: string): void;",
    Deliver: func(ctx context.Context, d workflow.Delivery) error { /* send; dedupe on d.Key */ },
}}
```

The script gets a receipt `{id, status: "queued"}`, never the outcome. The
gate (validate, policy, approval) applies as for any call. Delivery is
at-least-once with a fixed `Key` (`agent:seq:index`), retried with backoff up
to `MaxAttempts`; `workflow.Permanent(err)` fails it at once. A hard kill
cancels what is still pending (it cannot recall a delivery already in flight),
a soft kill lets it go. The sweep re-offers rows whose job was lost. A script
that re-runs with a different call where an effect was already committed
fails the agent instead of delivering either version. An irreversible function
that is not an Effect keeps running inline, at-least-once, and is logged once
as such.

**When a repeat does harm** and the receiver cannot recognise `Key` (mail over
SMTP), set `Unrepeatable`. An attempt whose outcome nobody knows, an error, a
timeout or a worker that died in the middle, is then not repeated: the delivery
becomes `unclear` and a person decides. Return `workflow.NotPerformed(err)` for
an error after which certainly nothing has happened (the connection was
refused); only that is retried. The instance does not wait for any of this, it
only ever had the receipt.

| `POST /v1/effects/{id}` with `outcome` | Meaning |
| --- | --- |
| `performed` | it happened, record it as delivered |
| `retry` | do it again, at the risk that it happens twice |
| `abandon` | leave it |

`POST /v1/effects/{id}/cancel` takes a delivery back before its first attempt
(`cancelled`). Once an attempt has begun it is `409`: it may have happened.

Whoever may approve the function may decide. `GET /v1/effects?status=unclear`
lists what is open, and `effect_unclear` and `effect_resolved` are events a
webhook can subscribe to. See [ADR-0024](../docs/adr/0024-outbox-for-effects.md).

**A sign-in that has expired.** A function or a `Deliver` that fails because a
person has to sign in again returns `workflow.NeedsConnection("mail/ada", err)`,
and only while nothing has happened yet. The agent then waits (reason
`connection`), or the delivery is held back (`blocked`, and the attempt does not
count). The event `connection_needed` reports the first failure, and
`GET /v1/connections` lists what is needed. After the sign-in the application
calls `ConnectionReady`, or `POST /v1/connections/ready` with
`{connection}`, and everything that waited makes the same call again. The name
is the application's own; the engine stores no credentials. A script does not
notice any of it and cannot catch it.

**Erasing contents.** Nothing is erased unless somebody asks for it.
`PUT /v1/retention` sets for how many days after its end an instance keeps its
contents, for one definition or as the tenant's default. It holds for instances
that have ended already, so `dry_run: true` first says how many are due.
`POST /v1/agents/{id}/erase` does it at once, for a person who asks to be
forgotten: the engine knows no persons, the application says which instances
are theirs.

Erased for good are the steps, the state, the result, inputs, messages, signals,
the arguments and results of calls, what was approved and why, and every text
in the feed. What stays is that it ran, when, at what cost, the name and outcome
of each call, and who decided what and when, with a checksum of what was
approved. An instance goes together with the agents it started. One that has
not ended, or has a delivery that is pending, blocked or unclear, is refused
with `409` and the list; a retention waits for it. Asking for erased contents is
`410`, so that nobody takes the instance for one that did nothing.

Not reached are copies: backups, traces, logs, what a receiver already has,
exported scenarios, and for up to 14 days the shadow runs and replays made of
the instance.

## Workflows

A workflow is a JavaScript program a person wrote, run durably by the same loop
as an agent ([ADR-0027](../docs/adr/0027-a-workflow-is-a-program-run-of-the-agent-loop.md)):
the model is never asked what to do next. It waits for people and for other
agents without holding a process, survives a restart, and goes through the same
gate as everything else. A judgment inside it is delegated to an agent. The lead
example, with eight scenarios, is
[`examples/rechnungsfreigabe`](examples/rechnungsfreigabe/README.md).

**Definition.** `{"id", "kind": "workflow", "code" | "code_file", "agents": ["klassifizieren@1"],
"packs", "allow_irreversible", "limits", "watch_count"}`. `agents` names the
agent definitions the script may call, each pinned to a version (without `@n`,
the latest at publish). A workflow cannot name another workflow. `code` is at
most 256 KiB, and `MaxCallsPerScript` defaults to 500 (a definition can lower
it; `continueAsNew` is the way past it). The input is any JSON and is
`input` in the script.

**Language.** `"language"` is what `code` is written in; without it, JavaScript. A
host adds others with `Options.Languages`, the same for every process that
publishes, simulates or runs workflows. Python comes from
[`gpy/adapters/workflow`](https://github.com/mind-vm/gpy/tree/main/adapters/workflow)
and is where workflows are going ([ADR-0042](../docs/adr/0042-workflows-move-to-python.md)).
A Python workflow can be published, run, simulated, drawn (with live state and
coverage), proposed by the assistant and moved between versions. The Blueprint
and edits in the diagram are missing, and the engine says so when asked.
`Authoring.Language` is the language the assistant writes in: its catalog then
describes that language, and a draft that names none is in it. An instance
never changes its language, and a worker that does not know the language leaves
the instance to the others.

**Builtins.** All are synchronous: there is no `await`, and no `call()`.

| Call | Does |
| --- | --- |
| `agent(name, input, {budgetMicros?})` | runs a child agent and returns its answer; throws if it fails. With an `output_schema` on the agent the answer is an object |
| `approve(role, data, {ttl?, remind?, then?, postpone?})` | asks a person with that role; `true`, or `false` for a no or an expiry. Each call is its own question |
| `review(role, data, {edit?, confirm?, ttl?, remind?, then?, postpone?})` | asks like `approve`, and the person may change the fields named in `edit` before saying yes. Returns `{approved, data, edited, expired, withdrawn, reason}`: `data` with their changes, `edited` the names of the changed fields, `expired` true when the deadline passed, `withdrawn` when the question was taken back. A no is `approved: false`, not an error. `confirm: ["to"]` lets the yes cover the recipient as well: a send of this instance to exactly that value does not ask again because a third party wrote it. `data` must be an object |
| `all([() => agent(...), ...], {timeout?})` | runs the branches together, returns their answers in listed order; throws for the first failed one |
| `race([() => agent(...), ...], {timeout?})` | returns `{index, value}` of the first to end and kills the rest |
| `sleep(ms)`, `ask(...)` | as for agents |
| `signal(name, {timeout?})` | waits for a message an outside system sent to this instance and returns its payload (an object); `null` when the timeout passed first. Signals of a name are taken first in, first out, one per call, and one sent before the call is waiting for it |
| `correlate(key)` | gives this instance a business key (a string, an invoice number) that an outside system can address a signal to, with the workflow's name. A second live instance of the workflow with the same key, a malformed key, or a different key than the one already set throws an error the script can catch; the same key again does nothing. The key is free again when the instance ends. It has no node in the diagram |
| `version()` | the definition version this run started with, a number. Use it like `patched()` in other workflow engines: `if (when("new from v3", version() >= 3)) { ... }` lets a waiting instance keep the old behaviour while new runs take the new one. It is the version the *run* started with, not the one the instance holds now: moving an instance to a later version does not change it, so a replay after a wait takes the same branch every time; a `continueAsNew` starts a new run and so takes the then-current number. It has no node in the diagram. `version` is now a reserved workflow name: CheckWorkflow refuses `const version = ...` and parameters named `version`; a stored definition that uses the name keeps running but cannot be republished unchanged, and its diagram endpoint now refuses it; a host Effect named `version` is refused by `New` |
| `stage(name)` | a named section of the process, in the feed and in the report |
| `when(label, condition)` | wraps every `if`, `switch` and `?:` test, so the flow can be drawn |
| `continueAsNew(x)` | `return continueAsNew(x)`: ends this run and starts a fresh one with `x` as `input`, carried in state only |
| `ms("30d")` | a duration in milliseconds |

Host functions registered by the embedder (`Capabilities`, `Effects`) are
called by name, directly, and keep their class: a `Write` is gated, an `Effect`
goes through the outbox. A workflow cannot use the `ai` pack: judgment is an
agent's.

**Rules.** `scriptcheck.CheckWorkflow` refuses at publish, at draft simulation
and in `workflow check`: a non-literal first argument of `agent`, `approve`, `review`,
`stage`, `when` and `signal` (a signal's name must also be 1 to 64 letters,
digits, `_`, `.` or `-`, its options an object with only `timeout`, and the call
a step of the script, not a branch of `all`/`race`); a builtin that is aliased, shadowed, passed as a value or
reached through `globalThis`; an `agent()` name not in `agents`; `stage()`
anywhere but a top-level statement; `agent`/`approve`/`review` inside a function other
than the thunk of an `all`/`race`; a branch that is not a single call; an
`if` whose test is not a `when`; `await`, `async`, generators,
`answer`, `done`, `exit`, `state`. The message names the line and the fix.

**Signals.** `Engine.Signal` sends one to a live instance, by id or by the
business key it was started with (`StartSpec.Key`, unique among a definition's
live instances). It is buffered per instance (at most 100 untaken) until a
`signal(name)` takes it, so one sent early is not lost, and the names a version
waits for are stored with it: any other name is refused. The payload is foreign
text to the taint check, like a child's answer. The HTTP surface and CLI come in
a later PR.

**What a wait costs.** A script that waits (an approval, a child, `sleep`, `signal`) is
run again from the top when it wakes. Calls before the waiting one come back
from the call cache, so only code outside gated calls runs twice. A handler
that has had a side effect must return an error, not throw. See
[ADR-0028](../docs/adr/0028-children-are-agents-a-parent-waits-on-an-event-suspension.md).

**Output schema.** An agent definition may carry `output_schema`, a documented
subset (`type`, `properties`, `required`, `items`, `enum`, `minimum`,
`maximum`; any other keyword is refused at publish). The model is told the
schema in its system prompt and corrected on a violation; `agent()` throws if
the answer still does not fit. An agent without one is unchanged.

**Taint.** An address that only a child agent produced, and that no person
wrote, needs approval before an Effect sends to it, exactly as one read from a
web page does.

**Watched versions and kill.** The first instances of a new version are
watched (`watch_count`, default 20): their events carry `watched` and the
version, the `watched` webhook event reports start, completion and every
failure, and traces are marked. `workflow definition unwatch` ends it by hand;
`workflow kill --version N [--hard]` stops every running instance of that
version and retires it, so it starts no more.

**Simulation.** `workflow simulate` and `POST /v1/simulations` run a workflow
scenario (`workflow: id`, or an inline `definition:` with `kind: workflow`) with
nothing real behind it. `input:` is any JSON; `agents:` answers each child with
`returns`/`error` or runs it with scripted `llm:` replies; `answers.approvals`
is keyed `approve:<role>`, or `review:<role>` with the changed fields under
`edits:`; `expect:` takes `stages`, `output` (a JSON subset),
`agents`, `effects` (`contains:` is a text in one of the arguments) and the rest. The clock is virtual, so a 30-day `sleep` costs nothing,
and a `race` is won by the child that ends first in virtual time. A simulation
of `continueAsNew` stops at the continuation. The simulator and the engine use
one decision and delivery code for `all`/`race`/timeouts; a parity test holds
them together, and `TestRechnungsfreigabeE2E` holds the engine to the
example's scenario files.

**Modell-Probe.** A scripted scenario answers "does the code around the model
behave?", not "does the model still do the right thing after a prompt or model
change?". A scenario with `model: real` and `probe: {runs: 20, pass: 18}` runs
20 times on the real model with a made-up world and says how many runs passed
against the threshold the file holds, so CI decides by what was reviewed. The
verdict is `met`, `missed`, or `incomplete` (a run ended in error, such as the
cost cap, and the threshold was not met; that says nothing about the model).
`workflow simulate --probe --max-cost-micros N` runs it offline, with
`OPENAI_API_KEY` and `OPENAI_BASE_URL` in the environment; without `--probe` a
probe file is listed and not run. The definition must carry `pricing`, because
the cost is counted from it. `Simulate` runs a probe only when the caller
passes `SimulationInput.Probe`; `Options.LLM` is never used for one. See
[docs/cli/simulate.md](../docs/cli/simulate.md) and
[ADR-0036](../docs/adr/0036-a-model-probe-runs-a-scenario-n-times-on-the-real-model-against-its-own-budget.md).
On the server, `POST /v1/simulations` takes a probe too: the tenant token or the
`simulator` role (the engine checks it, and an `agent:` actor is refused), a
monthly budget of its own (`workflow tenant probe-budget`; unset refuses every
probe, and it is separate from the shadow budget), a priced definition (and a
priced child for every agent a workflow probe may ask), and `runs` left out or
equal to the file's. The record carries `probe: {required, verdict}`, the
spend is the `probe` row of the ledger, and a run the model could not be asked
ends in error, so the verdict is `incomplete` and not `missed`. The MCP
`start_simulation`, `submit_scenarios` and the proposal check refuse a probe; a
proposal's review lists the latest probe of each pinned agent version
(`probes`), as information and never as a gate.

**CLI.** `workflow check --file def.json` (offline), `definition put`,
`definition unwatch`, `kill --version`, `simulate --definitions DIR --scenario
FILE|DIR`. A host that registers functions builds its own command with
`cli.Run` (see `examples/rechnungsfreigabe/cmd/rechnungsfreigabe`): the stock
binary registers none.

**API.** `PUT /v1/definitions/{id}` takes a workflow with `kind`, `code` and
`agents`; `POST /v1/agents` starts an instance with `input`; `GET
/v1/agents?parent=` lists its children; `POST /v1/approvals/{id}` is decided by
a principal with the role the script named. Migrations 0011 to 0015 add the
tables.

**Cron triggers.** A workflow definition may carry `triggers.cron`, up to ten:
`{name, schedule, tz?, input?, overlap?, missed?}`. `schedule` is five fields or
a descriptor (`@daily`, `@every 5m`, nothing finer than a minute); the zone is
`tz` (an IANA name, default UTC), and `CRON_TZ=` in the schedule is refused. A
periodic job (`trigger_tick`, every 30 s and once on start, run by the leader
like the sweep, so it needs a `worker` or `all` process) starts one instance per
slot, so a slot starts up to 30 s late. Each slot is decided once, whichever
engine ticks: the row is locked `SKIP LOCKED`, `trigger_runs` is keyed by
(trigger, slot) and the instance id is derived from the slot. `overlap: skip`
(default) starts nothing while the trigger's last instance has not ended;
`missed: once` (default) starts one instance for all slots that passed while
nothing ticked and records how many (`missed`), `skip` starts none. It starts
the version that was latest when the trigger was published; a killed version is
refused with the reason in `trigger_runs`, and publishing a new version re-arms
it (a schedule that did not change keeps its next slot). The input is the
publisher's own, so it is an ordinary start, not a foreign one. DST: a schedule with a fixed hour
(`30 2 * * *`, `@daily`) is a wall-clock time as in Vixie cron, so it runs once a
day through both changeovers: on the autumn day at the first 02:30, on the spring
day, when 02:30 does not exist, at 03:30. A schedule over every hour (`0 * * * *`,
`0 */2 * * *`) and `@every` count instants, so an hourly job also fires in the
repeated hour; `triggers next` shows the times. `overlap: skip` with an instance
that waits for days (a signal, an approval) blocks every slot until it ends; use
`allow`, or end the instance. A trigger that was due and not yet ticked keeps its
slot when a publish changes the schedule text. Decided slots are kept 90 days.
A `triggers.webhook.signals` entry must be a name the code waits for with `signal()`; publishing refuses any other. Slots missed beyond 10000 start only the latest, with `missed` recorded as at
least 10000. The tick runs in its own River queue (`triggers`).
`GET /v1/definitions/{id}/triggers` shows each trigger's state and last 20
runs. Migration 0020 adds the tables and `definitions.triggers`.

**Signals.** `POST /v1/workflows/instances/{id}/signals` and `workflow signal`
send what a `signal(name)` waits for. An instance is addressed by its id, or by
the `key` it was started with, which is looked for among live instances only:
a key that names another instance next month never inherits what was sent to
this one. The tenant token and principals holding the `signaler` role may send;
a retry should carry an `idempotency_key`, which makes it the same signal even
after the instance has ended. `workflow signal --tenant ID (--instance ID |
--workflow X --key K) NAME [payload.json] [--idempotency-key K]` goes straight
to the database like the other administrative commands.

**Moving waiting instances to a new version.** An instance runs the script its
log holds, not its definition's code, so publishing a fix does not reach the
instances already waiting. `POST /v1/definitions/{id}/migrations` with
`{from, to, dry_run, instances?}` (the tenant token only; `dry_run` must be
given, at most 200 instances, none named means every live instance of `from`)
and `workflow migrate-instances --tenant ID --workflow X --from 2 --to 3
(--dry-run | --apply) [--instance ID]...` replay the new code over each waiting
instance's recorded run and answer one result per instance: `migrated`,
`migratable` (a dry run), `divergent` (the call index, what it was, what the
new code does there, and its line in the new code) or `skipped` (running,
ended, another version, a target killed since, answer not yet taken, or "moved since the dry run"), or `failed` (that instance's apply went wrong and nothing of it was changed; the rest of the request went on, and the CLI exits 1). A signal the old version accepts by incoming webhook and the new one does not is `divergent`: its sender would be refused.
Only code after the wait may differ: the calls before it and the wait itself
(same signal and timeout, same approval, same sleep) must be the same, and a
marked call before the wait cannot be proven. A migrated instance keeps its
status, its approvals, its deadline and its `version()` (the run's, not the
new one); its script is the new version's, and its diagram state is placed on
the new version's diagram. This is the one place a stored step is rewritten:
read [ADR-0031](../docs/adr/0031-migrating-a-waiting-instance-rewrites-its-script-after-a-replay-proves-it.md)
before relying on it.

**Diagram.** `GET /v1/workflows/{id}/diagram` and `workflow diagram` draw a
workflow from its code; nothing is stored. A call to a function the script does
not declare and the language and sandbox do not provide (`createInvoice`,
`crm.lookup`) is drawn as a step named by its path: it can only be a pack
function, and no capability is built to find out. What the diagram cannot know
is which of them are effects, so **the API server and the worker must be given
the same `Effects`**: a server without them draws `notify` as a plain step while
the worker delivers it as an effect. `workflow diagram --file def.json
[--definitions dir] [--format flowjson|mermaid|blueprint] [--out file]` works offline
(the directory supplies the agents' descriptions); with `--tenant ID
--definition X [--version N]` it reads the stored version. Both need a binary
built with the host's effects, as `serve` does.

The Mermaid rendering shows the values the diagram lets you edit (a
threshold, a deadline) as a second line of the node, so an edit changes the
picture; FlowJSON is unchanged. `--format blueprint` (HTTP `format=blueprint`,
MCP `diagram` with `format: blueprint`) is the same code as a Blueprint
([ADR-0038](../docs/adr/0038-the-blueprint-is-a-second-projection-of-the-ast-exec-is-the-diagram-data-wires-are-only-what-the-ast-proves.md)):
exec nodes as in FlowJSON plus data nodes, pins (an agent's output pins come
from its pinned `output_schema`) and `fields` for the editable values, in an
envelope `{meta (with blueprint_version), blueprint}`.

**Diagram edits.** A node of the diagram lists under `data.edits` what a
customer may change there: a threshold (`set_threshold`), a deadline
(`set_deadline`) or an added approval (`add_approval`), or why not
(`blocked`). `workflow diagram edit --file def.json --edits edits.json
[--definitions DIR] [--roles a,b] [--out new.json]` applies them offline (the
diff on stdout, exit 1 on a refusal with its code); with `--tenant ID
--definition X --version N --code-hash H` it opens a case of its own
(`origin: diagram`) on the stored version, as the administrator `cli`, and
`workflow case propose-edits` and `workflow case withdraw` take the next steps.
Over HTTP the routes are in the table below, over MCP the tier `author` has
`diagram_edit`, `case_diagram`, `diagram_edit_propose` and
`case_withdraw_scenarios`. An edit is never published by the one who made it,
and the person who edited does not confirm the case either; the usual proposal
check judges it. Examples: `examples/rechnungsfreigabe/edits/`; design:
[ADR-0037](../docs/adr/0037-a-diagram-edit-is-a-typed-source-change-that-enters-the-authoring-loop-as-a-case-of-its-own.md).

**Instance state and coverage on the diagram.** `flowit-state` and `flowit`
put a running instance on its diagram, and `GET /v1/simulations/{id}/coverage`
puts a simulation's runs on it; all three speak Flowit's status format. Where a
branch arm contains no call, a live instance's state guesses the arm (the
shortest route between the calls it saw) and leaves an ambiguous route `idle`;
simulations record what every `when()` returned, so coverage never guesses.
Two things a UI must know: a browser's `EventSource` sends no headers, so the
stream is reached through a same-origin proxy that adds the bearer token; and
every open stream folds the run again on each change, which is cheap for one
viewer and linear in viewers.

## HTTP API

Every `/v1` route needs `Authorization: Bearer <token>`, a tenant token or a
principal's; a missing, unknown or revoked token is `401` with
`WWW-Authenticate`. A route acts for that tenant
only: another tenant's agent, approval or input is `404`, exactly like one
that does not exist. The tenant token is the admin credential. `X-Actor` names
the person behind an admin call and is stored as `tenant:<actor>` in
`decided_by` and on answers.

A principal (`workflow principal create --tenant ID --name NAME --roles a,b`)
has its own token and may only read, stream, decide approvals and answer
inputs; start, message, pause, resume, kill and definitions are `403` for it,
and its `X-Actor` is ignored (its name is the record). Who may decide a call
is `tenants.policy.approvers`, e.g.
`[{"functions":["payment.create"],"roles":["finance"]},{"classes":["irreversible"],"roles":["approver"]}]`:
the first matching rule decides (a rule with neither key matches all), and a
call no rule matches needs the role `approver`. A principal without the role
gets `403` and the approval stays pending; the tenant token may decide anything.
A workflow's `approve("role", data, {ttl})` is addressed to its role (`approvals.role`):
only that role, or the tenant token, may decide it, and the rules above are not
consulted. A no, and an expiry, are `false` to the script, not an error.
`review("role", data, {edit})` is addressed the same way. A yes to it may carry
`edits`, by field name; a field the script did not open, another kind of value
and a text that still holds a redaction placeholder are `400` and leave the
question open. The original stays in the payload and the changes in `edits`;
the event `approval_decided` names the changed fields and not their content. An
address a person writes into a review counts as theirs for the check on foreign
text; one the field already had does not. A field the script names in `confirm`
is the exception: the question names its value first, the list has it under
`confirm` for a surface to highlight, and a yes vouches for exactly that value,
in this instance and not in the agents it starts. A value that was shown with
something redacted in it is never confirmed.

**When nobody answers.** All of it is said in the script, so it can be read there:

- `remind: ms("1d")` sends the event `approval_reminder` that long after the
  question was asked. Whom it reaches, and how, is the application's business.
- `then: {role: "lead", ttl: ms("1d")}` (or a list, at most five; each may have
  its own `remind`) hands the question on when its deadline passes, with a new
  one (event `approval_handed_over`). It stays one question: `role` in the list
  is who is asked now, `roles` everybody who may answer, and that includes
  whoever was asked before. Only after the last deadline has it expired.
- `POST /v1/approvals/{id}/postpone` puts the deadline off for somebody who
  waits for information. Who may decide may do it, up to `postpone: ms("14d")`
  over all postponements; without the option it is the deadline once more, and
  `0` forbids it. `postponable_until` in the list is the latest time accepted.

In a scenario `expire` hands the question to the next role, so a list of
answers goes through the stages: `["expire", {decision: approve, role: lead}]`.
Errors are `{"error": "..."}`; the engine's `ErrNotFound` is `404`, `ErrState`
`409`, `ErrForbidden` `403`, a malformed request `400`.

| Route | Does |
| --- | --- |
| `PUT /v1/definitions/{id}` | publishes a version: `{model, system_prompt, packs, allow_irreversible, limits, pricing}`, or for a workflow `{kind: "workflow", code, agents?, description?, triggers?}` (`model` optional); `201 {id, version}`; `400` for code a workflow check refuses or an unknown agent |
| `GET /v1/definitions/{id}/triggers` | the definition's cron triggers: `{cron: [{name, schedule, tz, next_fire_at, source_version, overlap, missed, last_instance_id, runs: [last 20 slots]}]}` |
| `GET /v1/definitions/{id}`, `/versions/{v}` | one version, with `code` and `code_hash`; the latest without a version |
| `GET /v1/me` | who the bearer is: `{name, admin, roles, tenant: {id, name}}`; the tenant token is `tenant` (or `tenant:<X-Actor>`) with `admin: true` and no roles; never the token; any authenticated caller |
| `GET /v1/workflows` | the tenant's workflows (not agents), ordered by id: `{workflows: [{id, description, version, code_hash, published_at (UTC), open_case}]}`; `open_case` is true while an authoring case for it is not closed; any authenticated caller, like the diagram |
| `GET /v1/workflows/{id}/diagram?version=N&format=flowjson\|mermaid\|blueprint` | the workflow's diagram, derived from its stored code (ADR-0029): a FlowJSON envelope `{meta, diagram}` (default), Mermaid text (`text/plain`) or the Blueprint envelope `{meta (blueprint_version), blueprint}` (ADR-0038); the latest version without `version`; `404` unknown, `400` for an agent ("definition X is an agent, not a workflow") |
| `GET /v1/workflows/instances/{id}/flowit-state` | where an instance stands, on the diagram of the version it is pinned to, in the shape of Flowit's `setStatuses`: `{code_hash, nodes: {id: {status, message?, badge?}}, edges: {id: status}}`. Every node is listed (`idle` included, so a client can reset); only edges with a status are. Folded from the current run's events (ADR-0029); `404` unknown, another tenant's, or not a workflow instance |
| `GET /v1/workflows/instances/{id}/flowit` | the same state as a live Flowit run stream (SSE, `data:` frames only, no `event:` line): `run.start`, the current picture, then `node.status`/`edge.status` on every change; `run.end`, or `run.error` (`failed: <node ids>`, `stopped`) once the instance is finished and nothing is still queued (waits at most 30 s for a last effect). `?runId=` is echoed; a reconnect (`Last-Event-ID`) to a finished instance is `204` |
| `POST /v1/agents` | `{definition, version?, message, initial_state?}` starts an agent; a workflow takes `input` (any JSON) instead of `message`, and optionally a `key` (its business key, shown as `correlation_key`; `409` while a live instance of the definition has it); `201` |
| `POST /v1/definitions/{id}/migrations` | `{from, to, dry_run, instances?}` moves the waiting instances of version `from` onto `to` where a replay proves it safe (ADR-0031); `200 {dry_run, results: [{instance_id, outcome, reason, at?}]}`; tenant token only (`403` otherwise), `400` for a missing `dry_run`, equal versions, an agent or more than 200 instances, `404` an unknown definition or version |
| `POST /v1/workflows/instances/{id}/signals` | `{name, payload?, idempotency_key?}` sends a signal to a live workflow instance; `202 {id, instance_id, name, payload, source, sent_by, idempotency_key?, created_at, delivered, duplicate}`: `delivered` says the instance was waiting and is woken, false that the signal is buffered for its `signal()`; `duplicate` that the same `idempotency_key` had already sent this very message and nothing was written. `403` without the tenant token or the `signaler` role, `404` unknown or another tenant's, `409` the instance has ended or the key was used for another message, `413` payload (or body) too large, `422` a name the version does not wait for or a payload that is not a JSON object, `429` the instance already holds 100 untaken signals |
| `POST /v1/workflows/{definition}/signals` | the same with `key` in the body: addresses the live instance of the definition that was started with that key; `404` when none is live |
| `GET /v1/workflows/instances/{id}/signals?after=&limit=` | `{signals: [...]}`, oldest first, at most `limit` (default and cap 1000) with an id above `after`: page by the last id seen, so an instance with more than a page is read to its end; `400` on a value that is not a non-negative integer. Each signal has `consumed_at`, `consumed_seq` and `consumed_index` once an instance has taken it |
| `GET /v1/agents?status=&parent=&origin=` | the tenant's agents, newest first (at most 1000); `origin` is `api`, `cron`, `webhook`, `child`, `mcp` or `unknown` (started before origin was kept), anything else is `400`; each agent names `origin`, `origin_ref` (trigger id, Webhook-Id, parent id) and `started_by` (audit only, never trusted); `parent` lists the agents one workflow instance started with `agent()`, each of which names it in `parent_id` |
| `GET /v1/agents/{id}` | status, waiting reason, suspension, budget use |
| `POST /v1/agents/{id}/messages` | `{message}`; `409` for a workflow instance, which takes no messages |
| `POST /v1/agents/{id}/pause`, `/resume`, `/kill` | resume takes an optional `{message}`, kill an optional `{hard}`; all answer with the agent |
| `POST /v1/agents/{id}/input` | `{value, input_id?}` answers the agent's `ask()`; `409` if it is not waiting for input |
| `GET /v1/agents/{id}/steps?after=&limit=` | the step log (default page 200, at most 1000) |
| `GET /v1/agents/{id}/stream` | Server-Sent Events, below |
| `GET /v1/approvals?status=` | the tenant's approvals |
| `POST /v1/approvals/{id}` | `{approve, reason?, edits?}`, `edits` only for a `review()` (the list names its `editable` fields); `409` if already decided or the agent is not waiting for it |
| `POST /v1/approvals/{id}/withdraw` | `{reason?}`; closes a question that no longer needs an answer (the customer was called). The script goes on as after a no, a `review()` says `withdrawn`. For the tenant token and whoever may decide; `409` once it is decided |
| `POST /v1/approvals/{id}/postpone` | `{until, reason?}`; moves the deadline of an open question to a later time; `400` past `postponable_until`; `409` once it is decided |
| `POST /v1/effects/{id}/cancel` | `{reason?}`; takes back a delivery before its first attempt; `409` once one has begun |
| `POST /v1/definitions/{id}/versions/{v}/kill` | admin: `?hard=true` optional; stops every running instance of the version and retires it, answers `{killed: n}`; a start on it is then `409` |
| `POST /v1/definitions/{id}/versions/{v}/unwatch` | admin: closes the version's watch |
| `POST /v1/agents/{id}/erase` | admin: erases the contents of an ended instance for good; `409` with `effects` while deliveries are open |
| `GET /v1/retention` | admin: `{retention: [{definition?, days, set_by, set_at}]}`; without `definition` it is the tenant's default |
| `PUT /v1/retention` | admin: `{definition?, days, dry_run}`, both `days` and `dry_run` required, `days: 0` removes the setting; answers `{due: n}`, the instances past their time |
| `GET /v1/connections` | admin: `{connections: [{connection, since, agents, effects}]}`, the sign-ins something waits for |
| `POST /v1/connections/ready` | admin: `{connection}`; answers `{woken: n}`. A call that still fails goes back to waiting |
| `POST /v1/webhooks` | admin: `{url, events?}`; `201` with the `secret`, shown only now |
| `GET /v1/webhooks` | admin: `{webhooks: [{id, url, events, created_at}]}`, never the secret |
| `DELETE /v1/webhooks/{id}` | admin: stops it and drops what it had not delivered; `204` |
| `POST /v1/simulations` | `{scenario: {...}` or `scenario_yaml: "..."`, `definition?` (a draft that replaces the scenario's agent), `runs?` (at most 20; a probe's count is its file's, up to 50)`}`; `202`. `400` names the field, `429` over `MaxActiveSimulations` |
| `GET /v1/simulations/{id}?wait=30s` | status, and the report once `done`; waits up to `wait` (at most 60s) and answers the current state when it runs out |
| `GET /v1/simulations` | the tenant's simulations, newest first, without reports |
| `GET /v1/simulations/coverage?ids=a,b` | the same picture merged over 1 to 50 simulations of one workflow: they must all be `done` scenario simulations of the same snapshot (same workflow version or draft code, same agent definitions), or `400` names the first odd id; an unfinished one is `409`, a shadow id `404`; `403` without the `simulator` role |
| `GET /v1/simulations/{id}/coverage` | what the simulation's runs covered of its workflow's diagram, as Flowit status JSON: a node some run reached is `done` with the number of runs as badge (`3×`) and the scenario names as message, a node none reached is `skipped` (never `idle`, which clears a status); edges traversed are `done`. Over the definition snapshot the simulation ran against. `404` unknown or another tenant's, `400` for an agent, `409` until it is `done` (queued, running or failed), `403` without the `simulator` role |
| `POST /v1/shadow-runs` | `{scenario: {...}` or `scenario_yaml: "..."` (with a `shadow:` block), `definition?`, `instances?` (up to 20 real instance ids of the same definition) or `window?: {since, until, limit?}`, neither meaning the scenario's own input`}`; `202`. `400` for a host not in the tenant's `allow_hosts`, a tenant without a shadow budget, an unpriced definition or a bad source; `404` for an instance that is not the tenant's; `429` over `MaxActiveSimulations`; `403` without the tenant token or the `shadow` role |
| `GET /v1/shadow-runs/{id}?wait=30s` | as a simulation, plus `sources`, `hosts`, `cost_micros` (what the model calls cost so far) and `expires_at`; each run in the report names its replayed instance under `source`. `404` unknown, another tenant's, or not a shadow run |
| `GET /v1/shadow-runs` | the tenant's shadow runs, newest first, without reports |
| `DELETE /v1/shadow-runs/{id}` | deletes the run and its report now; `204`. What it spent stays in the month's ledger |
| `POST /v1/replays` | `{scenario: {...}` or `scenario_yaml: "..."` (with a `replay:` block), `definition?` (a draft to replay instead of the published version), `instances?` (up to 50 ended instance ids) or `window?: {since, until, limit?}`; one of the two`}`; `202`. `400` for a scenario without a replay block, no source, a waiting or running instance or a bad source; `404` for an instance that is not the tenant's; `429` over `MaxActiveSimulations`; `403` without the tenant token, the `replay` or the `shadow` role. A `replay:` block posted to `/v1/simulations` or `/v1/shadow-runs` is `400` with a pointer here |
| `GET /v1/replays/{id}?wait=30s` | as a simulation, plus `sources` and `expires_at`; each run in the report names its instance under `source`, how far the new code followed the record under `replay` (`recorded`, `answered`, the first `divergence`) and what it did differently under `diff`. `404` unknown, another tenant's, or not a replay (a replay id is `404` on `/v1/simulations/{id}`, its `/coverage` and `/v1/shadow-runs/{id}`) |
| `GET /v1/replays` | `{replays: [...]}`, the tenant's, newest first, without reports |
| `GET /v1/replays/{id}/runs/{run}/case` | the run (1-based) as a scenario file, `text/yaml`, never cached: the instance's recorded answers as the case's answers and what it did as its expectations, redacted, headed by a warning that it holds production data. Same roles as the replay; `404` for a run that is not there; `400` over 1 MiB |
| `DELETE /v1/replays/{id}` | deletes the replay and its report now; `204` |
| `POST /v1/authoring/cases` | `{definition_id, intent, criteria: [text], interface?}`; `201`, the case with criteria numbered `K1...` and a `criteria_hash`. Role `author`. `Idempotency-Key` makes a retry the same case |
| `GET /v1/authoring/cases[?status=]`, `GET /v1/authoring/cases/{id}` | the case (never code): criteria, interface, scenarios with who wrote them. Role `author` or `publisher` |
| `PUT /v1/authoring/cases/{id}/criteria` | `{criteria, interface?}` replaces them while no person confirmed; `200`; `409` after. Role `author` |
| `POST /v1/authoring/cases/{id}/criteria` | `{criteria: [text]}` appends; after the confirmation they are marked `added_after_freeze`; `201`. Role `author`. `Idempotency-Key` makes a retry add once |
| `POST /v1/authoring/cases/{id}/criteria/confirm` | `{hash}`, the `criteria_hash` the person read; `200`; `409` when the criteria changed since. Role `publisher`, never together with `author`; not the one who opened the case |
| `POST /v1/authoring/cases/{id}/scenarios` | `{scenario_yaml}` (one) or `{scenarios: [{...}]}`; `201`. Role `author`; `409` until the criteria are confirmed; `Idempotency-Key` as above |
| `GET /v1/authoring/cases/{id}/proposals` | `{proposals: [...]}`, newest revision first (at most 500); role `author` or `publisher`, or the tenant token |
| `POST /v1/authoring/cases/{id}/proposals` | `{draft: {kind, code, agents, packs, ...}}`; `201`, status `checking`: the engine runs scenarios, coverage and counter-tests itself. Role `author`, and not one who wrote a scenario of the case (`403`). `Idempotency-Key` makes a retry the same proposal |
| `GET /v1/proposals/{id}[?format=mermaid]` | the Vorlage a person reads: criteria with outcome, scenarios as stories, diff, widened rights, diagram, coverage, counter-tests; `format=mermaid` is the draft's diagram as text. Role `author` or `publisher` |
| `POST /v1/proposals/{id}/publish` | the next version of the definition, in one transaction with the case closing; `200`. Role `publisher`, never together with `author`, and not the proposer; `409` unless `ready`, or when the base version moved (the proposal becomes `stale`) |
| `POST /v1/proposals/{id}/decline` | `{reason}`; `200`; the case stays open. Role `publisher` |
| `POST /v1/workflows/{id}/edits` | `{base_version, code_hash, edits: [{op, node, ...}]}` (up to 10; `code_hash` is the `meta.code_hash` of the diagram you edited); `201 {case, edit, diagram, changes, next, proposal?}`: the edit lands in a case of its own, `diagram` is the draft's with `data.edits`. `422 {error, code, node, index}` for an edit the diagram refuses; `409` for a `base_version` that is not the latest (it names the latest) or a changed hash; `404` for a version that does not exist (the text names the latest there is); `400` for version `0` or none. Role `author`; recorded `via: api`. `Idempotency-Key` makes a retry the same edit |
| `POST /v1/authoring/cases/{id}/edits` | `{code_hash, edits}`, a follow-up to the diagram case; `code_hash` is the draft's. Same answers. Role `author` |
| `POST /v1/authoring/cases/{id}/edits/propose` | `{code_hash}` of the latest edit; `201`, the proposal (`checking`), by the same rules as `/proposals`. Role `author` |
| `POST /v1/authoring/cases/{id}/scenarios/withdraw` | `{names}`, carried scenarios only and only before the confirmation; `200`, the case. Role `author` |
| `GET /v1/authoring/cases/{id}/diagram[?format=blueprint]` | the diagram case's current draft with `meta.code_hash`, and `data.edits` for an author on an open case (left out for a publisher or a closed case, since an edit there would be refused); `format=blueprint` is the Blueprint envelope, whose `fields`, `bind` and `actions` are left out in the same cases, with the edited values as the fields' `initial`, and refusal hints on pins go too; any other `format` (Mermaid included) is `400`. Role `author` or `publisher` |
| `POST /v1/authoring/cases/{id}/close` | `200`; a publisher, the tenant token or the one who opened the case |
| `GET /healthz` | no token |

**Authoring.** The routes above under `/v1/authoring` and `/v1/proposals` are
the HTTP face of [ADR-0034](../docs/adr/0034-an-assistant-proposes-and-the-engine-checks-a-person-publishes.md):
criteria first, a person's confirmation, scenarios by a second writer, a draft the
engine checks itself, and a person who publishes. The tenant token passes every
route; a principal needs `author` to write and `publisher` to decide, and
`CreatePrincipal` refuses both on one principal. The roles are checked in the
engine as well as on the route, so the in-process assistant is bound the same
way. `author` is not `simulator` and not `shadow`: it reads no shadow run.
Every write that takes an `Idempotency-Key` is bound to its kind and body (a reuse for another request is `409`; keys starting `agent:` are `400`, reserved for the assistant) and claimed in its own transaction;
confirm, publish, decline and close are idempotent by state instead. The CLI,
direct to the database as the tenant's administrator (`cli`):
`workflow case list|show|confirm|close --tenant ID [--case ID] [--hash H]` and
`workflow proposal list|show|publish|decline --tenant ID [--proposal ID]` (list without `--case` covers the newest 1000 cases), where
`show` prints JSON, `--text` a page to read, `--format mermaid` the diagram. The
engine's rule that the one who opened a case does not confirm it holds for
administrators too: the tenant token over the API cannot confirm a case it
opened itself (same name, `tenant` or `tenant:<X-Actor>`), while `cli` is a name
of its own, so the CLI can confirm what the API opened. For a person, use a principal with the `publisher` role.

Authoring is opt-in. A host sets `Options.Authoring` (`cli.Options.Authoring` for
the served command) with the packs a proposal may name; without it no proposal
can be made. The roles are `author` (open cases, write criteria, submit
scenarios, propose) and `publisher` (confirm criteria, publish, decline).
`workflow serve --authoring-packs a,b` (or `WORKFLOW_AUTHORING_PACKS`) sets
the same list without code; each name must be a capability or effect of the
binary, or the command exits naming it, and every process that proposes must
use the same list as the workers that check. `CreatePrincipal` refuses `author`
together with `publisher`, `shadow`, `replay`, `mcp.contents` or `mcp.ops`: the
one who writes code stays away from the decision and from production data. The
two `mcp.` roles are reserved names for the MCP server's tiers (the HTTP API
does not honour them). A scenario file exported from a replay carries a `case:`
block (instance, replay, exported_at); `StartSimulation` refuses it for every caller,
admin and replay included, since the stored report is readable by the simulator
role and the answers in it are recorded production data. That
is an accident guard, not a boundary: `workflow simulate` on the file (or replaying the instance) is the way to run it. The in-process assistant acts as `agent:<id>` with `simulator`
and `author`, never as an administrator. Names starting `authoring.` are
reserved for the engine. The worked example is
`examples/rechnungsfreigabe/autor`.

**Proposal check.** `workflow propose-check --file def.json --scenarios DIR --criteria FILE
[--definitions DIR]` judges a draft the way the engine will judge a proposal (Phase 2.6), offline: every
scenario passes; every criterion (`criteria: [K1]` in a scenario, `[{"id","text"}]` in the file) has a
passing scenario; every stage and every way out of a branch or approval is exercised (idle counts as
uncovered); and every deliberately wrong copy of the code (a `when` negated, a `>` turned into `>=`, an
`approve` or `review` that always says yes, a person's change to a `review` lost, an effect call dropped) is failed by some scenario. It prints the result
as JSON, each blocker on stderr, and exits 0 ready, 1 blocked, 2 usage, 3 checker error. There is no
override: the way out of a surviving copy is a scenario.

**Coverage.** `workflow simulate --scenario DIR --coverage out.json` writes what the runs of all
scenarios covered of the workflow's diagram, in the same shape as `GET /v1/simulations/{id}/coverage`
(all scenarios must run one workflow). A node is `done` when a run provably went through it (badge
`k×` for k runs, message the scenarios), `skipped` when no run can have, and `idle` when the runs do
not say. Which way a branch went is read from the report's `branches`: `when()` is not a gated call,
so the simulator logs each `when()` the last execution of the script evaluated (position, label,
outcome), and coverage follows only those arms. A test without `when()`, or a report made before the
log, leaves both arms open and what only they lead to `idle`, never `skipped`. A run that did not
complete proves nothing past its last call, and a call that still waits counts as reached. Only the
workflow's own calls count, and it counts runs, not calls.

**Simulations.** A simulation runs a scenario against a definition with nothing
real behind it ([ADR-0025](../docs/adr/0025-simulation-is-a-gate-seam-that-fails-closed.md)),
as one River job per run on the `simulations` queue (`serve --simulation-workers`,
default 2; only a process with workers works it, so a `server` process queues
them and a `worker` or `all` process runs them). It needs the tenant token or a
principal with the role `simulator`, and leaves rows in `simulations` and
`simulation_runs` only: no agent, step, approval, event, outbox or webhook row
([ADR-0026](../docs/adr/0026-simulations-are-jobs-over-in-memory-runs.md)).
The definition and `tenants.policy` are copied at POST. The report is the one
`workflow simulate` prints.

**Shadow runs.** A shadow run replays real instances of a definition through a
scenario on the real model, reading production only through functions that
declared that safe ([ADR-0032](../docs/adr/0032-a-shadow-run-reads-for-real-only-what-a-pack-declares-side-effect-free.md)).
It is a simulation row of kind `shadow`, so it shares the queue and
`MaxActiveSimulations`, but it holds production data (what instances were told,
what real systems answered) and is therefore for the tenant token or the
`shadow` role only, never the `simulator` role: to a simulator a shadow run does
not exist, on `/v1/simulations` and `/coverage` alike, and a scenario with a
`shadow:` block posted there is refused with a pointer to `/v1/shadow-runs`.
Give the role to people who may read production data, not to an authoring
assistant. The operator sets the tenant's monthly budget with
`workflow tenant shadow-budget`; the API has no route for it. A report expires
after `Options.ShadowRetention` (default 14 days) and can be deleted sooner.

**Replays.** A replay runs a workflow again over ended instances and reports
where the new code leaves what each one did. The record of the instance
answers it: its input, signals, approvals, children and function results, so
no model and no real system is asked. It is a simulation row of kind `replay`,
sharing the queue and `MaxActiveSimulations`. It holds production data, so it
is for the tenant token and the `replay` or `shadow` role, never the
`simulator` role: to a simulator a replay does not exist, on `/v1/simulations`
and `/coverage` alike. The engine checks the same rule, so the guard on the
routes is not the only line. A report expires after `Options.ReplayRetention`
(default 14 days) and can be deleted sooner. A run can be exported as a
scenario file (`GET /v1/replays/{id}/runs/{run}/case`, `workflow replay
--export DIR`): the instance's recorded results become the case's answers, per
function in call order, and what production did becomes its expectations, so a
regression found once is a test that needs no database
(`workflow simulate`). The file is redacted and says in its header that it
holds production data; it also lists the Sensitive calls the record cannot hold
(the case has a gap there until someone answers them) and that `Math.random` is
not reproduced.

**Stream.** Frames are `id: <events.id>`, `event: <type>`, `data: <agentrun.Event JSON>`,
so a client of `agentloop serve` reads them unchanged. Besides the step types
(`user`, `execute_js`, `suspend`, `resume`, `execute_js_result`, `response`,
...) the feed carries `status`, `approval`, `approval_decided`, `input` and
`warning`; for those the fields are in `args`. Send the last `id` seen as
`Last-Event-ID` (or `?after=`) to continue: the replay comes from the events
table, then live events follow, woken by Postgres `LISTEN` on one connection
per process. A `: heartbeat` comment goes out every 15 s, and each one also
re-reads the table, so a lost notification costs latency, not an event. The
stream stays open after the agent finishes; close it from the client.

**Incoming webhooks.** A third party can start a workflow or send it a signal
with `POST /hooks/{tenant_id}`. This is the one route outside `/v1` and the one
that takes no bearer token: the call proves itself by a signature, and what it
may do is what the workflow's own published version declares in `triggers`
(`webhook.start`, `webhook.signals`; see Triggers). Create the secret once with
`workflow inbound secret rotate --tenant ID` (or `POST /v1/inbound/secrets`,
admin); `GET /v1/inbound/secrets` and `inbound secret list` show ids and expiry
and never a value. Rotating keeps the previous secret valid for 24 hours and
ends any older one, so at most two verify.

The sender sets `Webhook-Id` (1 to 200 of `A-Za-z0-9_:-`, the same on every
retry of one message) and `Webhook-Signature: t=<unix>,v1=<hex>` where `v1` is
the hex HMAC-SHA256, under the secret, of `<t>.<Webhook-Id>.<raw body>`. Several
`v1=` entries are allowed, to sign with both secrets while switching. The time
must be within 5 minutes of the server's. The body is JSON, at most 320 KiB:

    {"action":"start","workflow":"lead","key":"L-1","input":{...}}
    {"action":"signal","workflow":"lead","key":"L-1","signal":"paid","payload":{...}}
    {"action":"signal","instance":"<uuid>","signal":"paid"}

Signing from a shell:

    BODY='{"action":"signal","workflow":"lead","key":"L-1","signal":"paid"}'
    ID=msg_$(date +%s)   # reuse the same id when you retry this message
    T=$(date +%s)
    SIG=$(printf '%s.%s.%s' "$T" "$ID" "$BODY" | openssl dgst -sha256 -hmac "$SECRET" -hex | sed 's/^.* //')
    curl -X POST "https://host/hooks/$TENANT" -H "Webhook-Id: $ID" \
         -H "Webhook-Signature: t=$T,v1=$SIG" -d "$BODY"

Answers: `202` with the instance (the first time) or `200` with the stored
answer and `"duplicate": true` (a retry of the same id and body; ids are kept 7
days); `409` for the same id with another body; `403` when the signature is good
but the definition does not allow it; `413` over the limit; `400` for a malformed
envelope. Only a call that took effect is remembered, so a refused one (a `403`, or a
`404` for an instance that does not exist yet) can be retried under the same id
and succeed later; the price is that a captured, signed, refused request can
also be replayed within its five-minute window and take effect then. Everything
that fails to prove itself (unknown or malformed tenant,
wrong signature, stale time, missing headers) is the same `401` with the same
body. An instance started this way keeps what the sender wrote as foreign input,
and its first message is the constant `(started by webhook)`; a signal's payload
is untrusted too. The route logs neither body nor secret. It does no rate
limiting: put that in the reverse proxy in front of the server, where the client
address is known.

**Webhooks.** A subscription (`events` from `approval`, `approval_reminder`,
`approval_handed_over`, `approval_postponed`, `approval_decided`,
`input`, `status`, `effect_failed`, `effect_unclear`, `effect_resolved`,
`effect_blocked`, `connection_needed`,
`watched`; all when omitted) gets a `POST` per event:
`{id, type, tenant_id, agent_id, seq, created_at, payload}`, with
`Webhook-Id` (one per subscriber and event, the same on every retry: dedupe on
it) and `Webhook-Signature: t=<unix>,v1=<hex>`, where `v1` is HMAC-SHA256 of
`<t>.<body>` keyed with the secret. Reject a `t` that is far from your clock.
Any 2xx counts as delivered; anything else is retried after 2 s, 4 s, 8 s ...
(at most an hour) and given up on after 12 attempts. Delivery is at least
once, and the rows are written with the event, so an approval that opened is
always announced. The payload goes through the engine's `Redactor`. The
default client requires `https`, refuses to connect to loopback, private,
link-local, CGNAT, multicast and unspecified addresses (checked on the address
actually dialled, so DNS cannot sidestep it) and follows no redirects; embed
the engine with `Options.WebhookClient` to change that.

**Tracing.** With `Options.TracerProvider` (the CLI sets one when
`OTEL_EXPORTER_OTLP_ENDPOINT` is set, exporting OTLP/HTTP; the standard
`OTEL_*` variables configure it) a run is one trace, however many jobs and
processes its phases take: the id is kept in `agents.trace_id` until the run
ends, and the next run starts a new one. Each phase is a `workflow.phase`
span (`workflow.agent_id`, `workflow.tenant_id`, `workflow.phase` think/act,
`workflow.outcome`) with the loop's own spans (`agentloop.llm_call`, ...),
one `workflow.pack_call` per gated call (name, class, verdict, cached, ms) and
a `workflow.commit` beneath it. Deliveries (`workflow.effect_deliver`,
`workflow.webhook_deliver`) are traces of their own. Errors and call targets pass through the `Redactor`;
arguments and results are never attributes. Without a provider nothing is
recorded or stored.

## MCP server

`workflow mcp` serves the engine to an MCP client over stdio, acting as a
principal, with only the tool tiers it is asked for: `read` and `author` by
default, `scenarios`, `contents` (role `mcp.contents`) and `ops` (role
`mcp.ops`) on request. The assistant proposes and a person decides: there is no
tool to publish, confirm, decline, decide an approval or answer an input.
Instances it starts record `origin: mcp` and their input is foreign text. The
token comes from `WORKFLOW_MCP_TOKEN` or `--token-file`; run it beside the
engine, because the process holds the database URL. Client configuration and
the tiers table: [docs/cli/mcp.md](../docs/cli/mcp.md); design:
[ADR-0035](../docs/adr/0035-the-engine-is-reachable-as-an-mcp-server-publishing-is-not-a-tool.md).

## Tests

They need Postgres and skip without it locally; CI runs them against one and
fails on any skip:

```sh
docker run -d --name thinking-core-workflow-pg -e POSTGRES_PASSWORD=postgres -p 55432:5432 postgres:17
export WORKFLOW_TEST_DATABASE_URL='postgres://postgres:postgres@localhost:55432/postgres?sslmode=disable'
go test -race ./...
```

`cmd/workflow` also builds the binary and runs it as subprocesses: `TestRestartE2E`
kills a worker with SIGKILL while an agent waits for an approval and checks
that the next worker finishes it with every handler run once.

The URL is an admin connection: each test creates and drops a database of
its own from a migrated template.
