# Which pattern should a model-written script follow?

Researched 2026-12-01 against `main` at `3335de7`. No model calls were made;
the numbers are the existing bench results, the sandbox behaviour was checked
by running it, and the outside sources are linked where they are used.

## Answer

**Keep what the library does today: a plain script, with the global `state`
as the only thing that carries, shown to the model as its shape
([ADR-0017](../adr/0017-scripts-keep-data-in-state.md)).** It is as reliable
as every other carry that was measured, the cheapest of them, and it is what a
model writes without being taught — while keeping the carry one JSON value,
which is what the shape digest, `MaxStateBytes`, persistence and a future
resume after restart all need. The REPL alternative the big systems use
(every top-level variable survives) is unmeasured here and fits goja badly. The
real weakness of `state` is not reliability but silence: a few ways of losing
data raise no error. That, not a new pattern, is what is worth working on.

## The patterns compared

Reliability is step 1 ([01-reliability.md](../bench/01-reliability.md): ten
small tasks, six cheap models, 600 runs per arm) and step 2
([02-retrieve-join-compute.md](../bench/02-retrieve-join-compute.md): eight
data tasks, 144 runs per agent). Cost is step 1's dollars per passed task.

| pattern | reliability | cost | failure modes seen | fit here |
|---|---|---|---|---|
| **A** plain script, nothing carries | 89% step 1 (2% on the one carry task, p < 0.001 vs C); 99% step 2 | $0.00064 / pass; 04-carry $0.0032 / run (refetching) | lost data: 34 runs re-called a read-once function | trivial; fine when one script does the whole job |
| **B** `function main(state)` / `run(args)`, return carries | 95% (p = 0.84 vs C); not in step 2 | $0.00051 / pass; longer replies (325 vs 192 completion tok) | 6 runs kept rows in a local `const` and returned `state` without them — the same slip as C with one more place to make it | worked for months (ADR-0005); in the library it took 3.6 KB of protocol prompt to teach (ADR-0017) |
| **C** plain script + global `state`, shape shown (**today**) | 95%; 99% step 2; 96% through agentloop (L) | **$0.00033 / pass**, cheapest | 4 runs lost data in a local `const`; most failures are answering before reading (18 of 23 on 04-carry), which L's guard catches | one JSON value: digest, cap, persistence, restore all simple |
| **D** global `data`, values shown | 95% (p = 0.65); 98% step 2 | $0.00051 / pass; 10.5k prompt tok vs 1.4k on 240 orders, grows with data | never lost data; pays for it in prompt | the first thinking-core; dropped because values re-enter the prompt |
| **R** REPL scope: every top-level name survives | **not measured** | probably like C; no digest exists for it | unknown; in goja a second `const x` is a SyntaxError (checked) | poor — see below |
| **E** native tool calls (reference) | 82% step 1, 46% step 2 | 3.7× (step 1) to 65× (step 2) C per right answer | arithmetic in the head, rows miscounted | not a script pattern; here for scale |

Other choices inside a pattern:

- **Finish with `answer()`, not a return value or a last expression.** An
  explicit call is what smolagents does too (`final_answer`, [prompt][smol-prompt]).
  Its one measured failure — called too early — is caught by the loop's
  `unreadAnswerNotice` (L fails 4 of 18 on 04-carry in the first turn, C 18 of 23).
- **Last expression is the result** (Jupyter, `Sandbox.Execute`'s
  `autoReturn`) is *not* applied in `ExecuteTurn`: a script ending in a bare
  `rows.length` shows `(no output)`. How often models write that is unmeasured;
  the logs-only rule is what Cloudflare also uses ("by invoking
  `console.log()`", [Code Mode][cf]).
- **One big script vs many small turns** is decided by the task, not the
  pattern: in step 2 the median code run took one turn and carry did not matter
  (A = C = D). Carry matters only when a task forces a second look — data that
  can be read once, a question that arrives later, a human answer.
- **async/await** is what Anthropic's and Cloudflare's examples write
  ([MCP post][anthropic], [Code Mode][cf]). goja would parse it and never run
  the continuation ([ADR-0007](../adr/0007-goja-synchronous-runtime.md)); the
  prompt forbids it and 99% of first replies ran anyway, on every arm.
- **Closure per script** (today) lets a script use a top-level `return` and
  declare the same `const` every turn. A REPL scope loses both (checked in goja
  below).

## What the outside systems do

| system | shape of the code | what carries between executions |
|---|---|---|
| CodeAct, Wang et al., ICML 2024 ([paper][codeact], [repo][codeact-repo]) | Python snippets | a Jupyter kernel per chat session (JupyterKernelGateway in Docker), so variables persist; reports up to 20% higher success than JSON or text actions over 17 LLMs |
| HuggingFace smolagents `CodeAgent` ([prompt][smol-prompt], [docs][smol-docs]) | Python snippets, `print()` to observe, `final_answer()` to end | "The state persists between code executions" — the whole Python namespace |
| OpenAI Code Interpreter ([docs][openai]) | Python in a container | in-memory objects while the container lives; it "expires if it is not used for 20 minutes" and state is lost |
| Cloudflare Code Mode, 2025-09-26 ([blog][cf]) | TypeScript against a generated API, `console.log()` to report | nothing stated; a fresh V8 isolate per run, "run the code, and throw it away" |
| Anthropic, code execution with MCP, 2025-11-04 ([post][anthropic]) | top-level TypeScript with `await`, tool wrappers imported from files | the filesystem: intermediate data in `./workspace/`, reusable functions in `./skills/`; "the agent only sees what you explicitly log or return"; 150k → 2k tokens on its example |

So the field splits two ways: **REPL persistence** (CodeAct, smolagents,
Code Interpreter — all Python, all with a live process per session that
nobody promises to restore) and **fresh run plus an explicit store**
(Cloudflare, Anthropic — files; thinking-core — `state`). Every one of them
agrees with this library on the parts that were measured here: code over
tool calls, and the model sees only what it logs. None of the sources above publishes a
comparison of carry patterns; the step-1 table above is the only one found.

## Why not REPL scope here

- **goja is not a REPL.** Running two scripts in one runtime without the
  closure: `const x = 1` then `const x = 2` → `SyntaxError: Identifier 'x' has
  already been declared`; same for `let`; a top-level `return` → `Illegal
  return statement`. Python has no such error, which is why REPL scope is
  painless for CodeAct and smolagents. Making it work means rewriting top-level
  `const`/`let` to `var` before each run — a parser job, not a regex.
- **It is no longer one value.** Functions, closures and Maps survive in
  memory but not in JSON. The digest would have to enumerate globals,
  `MaxStateBytes` would have to measure something that is not serialisable,
  and a restart (ADR-0007's largest gap) could restore only the JSON-able part,
  silently.
- **A pooled sandbox would leak between sessions** unless every name is
  tracked; today `resetGlobals` drops every stray global before each turn.
- **The gain is unproven.** REPL scope removes exactly one measured failure —
  rows kept in a local `const` (4 of 600 under C) — and adds the redeclare
  error, which nothing has measured either.

## Notebook cells: each script's result by number (idea, 2026-12-24)

Between `state` and a REPL: every script keeps its own variables, and only what
it returns stays, as `out[3]` for script 3. The model sees the shape, as with
`state`. Nothing can be redeclared or overwritten unnoticed, and results stay JSON.

Counted in recorded coding runs (GLM-5.3 Flash and DeepSeek V4.1 Flash, about
5,090 scripts), under today's prompt, which promises neither:

| | |
|---|---:|
| scripts that declare a name of an earlier script again, `const` or `let` involved (an error in a REPL) | 31% |
| scripts that use `state` | 6% |
| scripts that fail because a name of an earlier script is gone | 6 scripts |
| calls repeated word for word with no write of the agent in between | 5% |
| result text that scripts which only repeat bring back | 1–3% |

So **not for coding now**: a model has to see code to change it, and a value in
`out[3]` does not show it. Two places where it may pay:

- **Data tasks**, where each step builds on the last. First step: `state` against
  `out[n]` on the tasks below.
- **A shorter history.** When an old result is dropped from the prompt, `out[12]`
  could still be searched, where otherwise a long test run is repeated.

## Risks of the current design

Checked by running `sandbox.ExecuteTurn` on `main` (a throwaway test, not
committed). Each of these succeeds without an error or a notice:

| script does | what happens |
|---|---|
| `let state = {…}` or `var state = {…}` | shadows the global inside the closure; the turn keeps **nothing**, the old state comes back |
| `state = rows` | replaces everything kept so far (the clobbering ADR-0017 names; never measured). The next shape shows it, so the model can notice |
| `state.m = new Map(…)`, `new Set(…)` | saved as `{}` |
| `state.d = new Date(…)` / `state.f = function…` | becomes an ISO string / dropped |
| `state = null` or `undefined` | empties state for the next turn |
| ends on a bare expression | the value is discarded, `(no output)` |

The prompt's "saved with JSON.stringify" covers the Map and Date cases for a
model that reads it. The first two rows are the ones a model would not
expect. [ADR-0012](../adr/0012-a-thrown-turn-is-routine.md)'s principle —
an error costs one turn, a silent loss costs a wrong answer — argues for
turning them into notices (shadowed `state`, keys that disappeared). That is a
small change in the loop, not decided here.

**Follow-up.** The first four rows no longer pass silently: `state` is now an
accessor whose setter throws (`state = x`, `state = null`,
`globalThis.state = x`), a script that declares its own `state` is refused
before it runs, and a Map, Set, function or class instance in state is named
by path in a notice in that turn's result. See
[ADR-0017](../adr/0017-scripts-keep-data-in-state.md), revision 2026-12-01.

## Measured and unmeasured

**Measured:** carry vs no carry (matters only on tasks that need a second
look); `main`/`state`/`data` reliability (equal) and cost (`state` cheapest);
code vs tool calls; the loop's answer-too-early guard.

**Unmeasured:** REPL scope; clobbering and shadowing rates; how often a model
reaches for a Map, a Date or a helper function it wants again later; the
last-expression habit; anything beyond six cheap models and these task sets;
restore after a restart. Step 1 has only one task that needs carry (04-carry,
60 runs per arm), and its pass rate mixes carry with answering early.

## Proposed step 3

Worth running only if REPL scope or merge-instead-of-replace is seriously on
the table; otherwise the notices above can be added without it. It reuses
`bench/reliability` and its scorer.

**Arms** (three):

| arm | what differs |
|---|---|
| C-state | control, as today |
| R-repl | no closure, no global reset between scripts; top-level names (vars, functions) persist; digest lists them with their shapes; prompt line: "Top-level variables and functions stay defined in later scripts." |
| G-guarded | C plus two notices in the result message: a script that declares its own `state`, and keys present before the script and gone after |

R needs either a small opt-in in `sandbox` (skip `resetGlobals` and the
wrapper, return a JSON snapshot of user globals) or a bench-local goja runtime;
G is bench-only. Both are a day of work.

**Tasks** (seven, every one multi-turn by construction; data that can be read
once, so refetching does not rescue a lost carry):

| task | separates |
|---|---|
| 04-carry (existing) | control |
| three-source join, each source readable once, question revealed last | clobbering (`state = invoices` after `state = customers`) |
| a follow-up message that adds a second dataset to the first | clobbering across messages |
| group by with a revealed-later question | Map in `state` (→ `{}` in C) vs a live Map in R |
| a custom date parser needed in turn 1 and turn 3 | function reuse (R) vs rewriting it (C) |
| two scripts that both naturally declare `const rows` | the redeclare error in R |
| state restored from JSON between turns (simulated restart) | what R loses that C does not |

**Size and cost.** 3 arms × 6 models × 7 tasks × 10 repetitions = 1,260
runs. Multi-turn runs cost $0.0006 (C) to $0.0014 (L) on step 1's 04-carry;
at ~$0.0015 a run that is **about $2, with a hard cap of `-budget 3`**.
Models as in step 1 (DeepSeek V4.1 Flash, GLM-5.3 Flash, Qwen3.6-35B-A3B,
gpt-oss-20b, Devstral Small, Gemini 3.5 Flash-Lite on Eden AI's EU endpoint
with zero data retention; see `bench/cmd/reliability/main.go`). 60 runs per
arm and task, 420 paired runs per arm pair for McNemar's test, as in step 1.

**Decision rule, fixed in advance.** Switch to R only if it beats C by a
significant margin *and* does not lose on the restart task; otherwise keep C
and adopt G's notices if they cut clobbering and shadowing losses.

[codeact]: https://arxiv.org/abs/2402.01030
[codeact-repo]: https://github.com/xingyaoww/code-act
[smol-prompt]: https://github.com/huggingface/smolagents/blob/main/src/smolagents/prompts/code_agent.yaml
[smol-docs]: https://huggingface.co/docs/smolagents/tutorials/secure_code_execution
[openai]: https://developers.openai.com/api/docs/guides/tools-code-interpreter
[cf]: https://blog.cloudflare.com/code-mode/
[anthropic]: https://www.anthropic.com/engineering/code-execution-with-mcp
