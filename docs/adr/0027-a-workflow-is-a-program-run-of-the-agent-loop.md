# ADR-0027: A workflow is a program run of the agent loop

- **Status:** Working
- **Confidence:** Medium — the mechanism carries the workflow engine end to end (definitions, children, approvals, all/race, simulation) and the lead example runs on it against Postgres with real processes; no tenant has run one under real load yet
- **Decided:** 2026-12-12
- **Last reviewed:** 2026-12-12
- **Consumers:** the workflow engine ([ADR-0020](0020-workflow-engine-as-its-own-module.md)),
  which runs every workflow definition as one; any host that wants a run whose
  script it writes itself.

## Context

A workflow is a script a person wrote, run durably: it waits for approvals and
for other agents, survives a restart, and is gated like everything else. The
loop already does all of that for a script the *model* wrote
([ADR-0021](0021-the-loop-as-a-state-machine.md),
[ADR-0022](0022-one-gate-for-host-calls.md),
[ADR-0023](0023-suspend-as-the-one-way-to-wait.md)). A second runtime for
workflows would duplicate the gate, the log, the replay and the phases, and
the two would drift. The only thing that differs is where the first script
comes from.

## Decision

- **`StepRequest.Script`, with a `Message`, starts a program run.** The host
  supplies the script and the model is never asked, in that Step or any later
  one. The `Message` is still the run's user step. The script is stored as an
  `execute_js` step whose `ToolArgs.Kind` is `program`, with its own pinned
  clock and seed; the user step carries the same kind, so a run that crashed
  between the two is still known to be a program.
- **A program run writes one terminal step.** Success writes `response` (the
  `answer()` text, or empty); a throw writes `error`. No result step, so no
  crash leaves a run open with nothing pending, which the next Step would hand
  to the model. The agent's per-turn rules (held answers, `AnswerCheck`,
  budget notices, `UserOutput`) do not apply: they speak to a model that is
  not there.
- **`advance` never Thinks on a program run.** One with no pending script and
  no terminal step gets an `error` step, "program run lost its script". The
  script also rides on the user step's `ToolArgs`, so a run whose script step
  was never stored (a crash, a failed write) is completed from the log by the
  next Step instead of failed. The sandbox and the state are prepared before
  the user step is written, so a failure there leaves nothing behind and the
  host retries with the same Message.
- **History is skipped.** Nothing reads it, and compacting it could spend a
  model call.
- **Waiting is unchanged**, plus one new reason: `sandbox.SuspendEvent`,
  answered by `ResumeDelivered` carrying a `Value`. It is its own reason so
  that nothing which answers a person (an input endpoint, a scenario's `ask`
  answerer) mistakes a machine's wait for a question. The `Value` lives in the
  resume step's `ToolArgs` and never in its content: stores treat a resume
  step's content as human text (`HumanTexts`), and a delivered value can be
  another agent's output. Stored values are redacted by `Config.Redactor`
  like every persisted step, so the script sees the redacted value on its
  re-run, not what the host delivered.
- **A call can wait twice at one index** (an approval, then an event in its
  handler), so the log and the sandbox keep a call's approval-stage and
  handler-stage resolutions apart; `Call.Resolved` is the handler's only.
- **A program's steps can outgrow `Step`'s window**, since it is one iteration
  however often it waits. `Step` grows the window, bounded, only when the
  newest steps do not reach their run's user step.
- **Hosts must refuse a Message-only Step on a program session.** A Message
  without a Script would start an agent run in a session of program runs, and
  rehydrate their steps as history. That check belongs to the engine; the
  core does not know which sessions are programs.

## Consequences

**Buys.** Workflows inherit phases, fencing, the gate, simulation, tracing and
the log from the loop with no second runtime. No prompt changes: the golden
file is byte-identical.

**What shipped on it.** The engine wraps a workflow's code and starts it as a
program run; `agent()` starts a child agent and waits on an event suspension
([ADR-0028](0028-children-are-agents-a-parent-waits-on-an-event-suspension.md));
`approve(role)`, `all`, `race`, `sleep` and `continueAsNew` are builtins over
the same suspension; the simulator runs the same wrapped script. No default
prompt moved. `continueAsNew` starts a fresh run whose only carrier is the
state, never a user step, so data an agent produced cannot be laundered into
text a person wrote.

**Costs.** A program run that fails before its script is stored is over, not
retried; the host starts a new one. A later agent-style run in the same
session would rehydrate the program run's steps as history, so hosts keep
program runs in sessions of their own. `StepResult` for a failed program
returns an error, so callers that treat `OutcomeFailed` with an error as an
infrastructure fault must read `Outcome`.

## What would change our mind

- A workflow needing the model mid-run (a hybrid) would want a program run that
  can Think; this record says it cannot.
- A host that needs the script's logs on a program run: today they are dropped.

## Cost of change

Low to medium. One request field, one `ToolArgs` kind, one reason and one
resume kind; stored `program` steps would need reading for as long as old runs
exist.

## Revisions

- 2026-12-12 — Written with the core change (Phase 2.3, PR1).
- 2026-12-12 — Working: the workflow engine, the simulator and the lead example
  (`workflow/examples/rechnungsfreigabe`) run on it (Phase 2.3, PR3a to PR9).
