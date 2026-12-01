# Step 3 — `state` that cannot be replaced, against step 1

Measured 2026-12-01 with [`bench/reliability`](../../bench/reliability/README.md): 1,200 runs, arms C
and L × six models × ten tasks × ten repetitions, $0.50 in all. Raw results:
[`bench/reliability/results/03/results.jsonl`](../../bench/reliability/results/03/results.jsonl),
generated report [`results/03/report.md`](../../bench/reliability/results/03/report.md).

The change under test (PR #34): `state = x` throws a TypeError that names the
fix, a script declaring its own `state` is refused before it runs, a Map, Set
or function left in state gets a NOTICE, and the protocol prompt moves what
state is onto its declaration:

| | step 1 | step 3 |
|---|---|---|
| bullet | Each script runs fresh; only `state` carries over, saved with JSON.stringify. You see its shape, not its values. | Each script runs in a fresh scope; only `state` carries over. |
| declaration | Persists between your scripts. You see its shape, not its values. | Saved with JSON.stringify for your next script; add fields, it cannot be replaced. You see its shape, not its values. |

## Verdict

**The guard and the new prompt keep step 1's reliability exactly — C 95% → 95%,
L 96% → 96% — at the cost of about 20–50 prompt tokens a run. The guard itself
never fired: in 1,200 runs no model replaced `state`, declared its own, or left
a Map or Set in it.**

- **No regression.** C passes 571 of 600 (step 1: 569), L 576 (575). Paired by
  model, task and repetition, the discordant pairs split evenly (C 9 against
  11, p = 0.82; L 8 against 9, p = 1.0). No model moves significantly.
- **No extra turns, because nothing tripped.** Mean turns 1.45 → 1.48 (C),
  2.17 → 2.23 (L); medians unchanged at 1 and 2. The only cost is the longer
  declaration: mean prompt 937 → 957 tokens (C), 1,547 → 1,599 (L), $0.00033 →
  $0.00034 per pass (C), $0.00052 → $0.00053 (L).
- **The guard is insurance on these tasks, not a fix for what fails.** The
  failures that remain are the ones step 1 found: an answer before reading the
  question, and rows kept in a local `const` and loaded again next turn. The
  guard cannot see the second — a local `orders` is not a `state` binding.
- **Recovery cannot be measured here.** With zero firings there is nothing to
  recover from. The guard's behaviour is covered by PR #34's unit tests, not by
  this run.

## Pass rate, step 1 against step 3

| arm | step 1 | step 3 | 95% CI (step 3) | step 1 only | step 3 only | p |
|---|---:|---:|---:|---:|---:|---:|
| C-state | 95% (569/600) | 95% (571/600) | 93–97 | 9 | 11 | 0.82 |
| L-loop | 96% (575/600) | 96% (576/600) | 94–97 | 8 | 9 | 1.00 |

Pairs are the same model, task and repetition number in the two steps; p is
McNemar's exact two-sided test, as in step 1. Within step 3, L against C is 13
against 8 (p = 0.38) — step 1 had 14 against 8.

### By model

| model | C step 1 | C step 3 | L step 1 | L step 3 |
|---|---:|---:|---:|---:|
| deepseek-v4.1-flash | 100% | 99% | 99% | 99% |
| glm-5.3-flash | 100% | 99% | 100% | 100% |
| qwen3.6-35b-a3b | 85% | 90% | 94% | 92% |
| gpt-oss-20b | 94% | 93% | 92% | 95% |
| devstral-small | 100% | 100% | 100% | 99% |
| gemini-3.5-flash-lite | 90% | 90% | 90% | 91% |

100 runs per cell. The largest move, Qwen3.6 under C (3 against 8 discordant
pairs), is p = 0.23.

### By task

Nine of ten tasks are within one or two runs of step 1 in both arms. On
04-carry, the one task that needs state, C goes 62% → 67% and L 70% → 75%.

| failure class | C step 1 | C step 3 | L step 1 | L step 3 |
|---|---:|---:|---:|---:|
| wrong_answer | 27 | 25 | 12 | 8 |
| lost_data | 4 | 3 | 3 | 8 |
| turn_cap | – | – | 10 | 6 |
| duplicate_effect | – | – | – | 2 |
| no_answer | – | 1 | – | – |

L's lost data rises from 3 to 8 while its turn-cap failures fall from 10 to 6;
both are on 04-carry, mostly Gemini and gpt-oss. Six of the eight load the
history into a local (`const orders = loadOrderHistory()`), never into state,
and call it again in the next script — step 1's slip, which no guard sees. The
other two (gpt-oss) did write `state.orders = orders`, but the same script then
threw (`answer(answer)` on a local named `answer`), so the turn kept nothing.
04-carry under L as a whole still improves (42 → 45 of 60), so 8 against 3 is
within noise, but it is the one number to watch: the bullet no longer says how
state is saved, only that a fresh scope does not keep locals.

## Cost and effort per run

| arm | step | turns (mean / median) | prompt tok (mean / median) | completion tok | script errors | $ per run | $ per pass |
|---|---|---:|---:|---:|---:|---:|---:|
| C-state | 1 | 1.45 / 1 | 937 / 601 | 192 | 0.13 | 0.00032 | 0.00033 |
| C-state | 3 | 1.48 / 1 | 957 / 604 | 189 | 0.12 | 0.00033 | 0.00034 |
| L-loop | 1 | 2.17 / 2 | 1,547 / 1,280 | 258 | 0.17 | 0.00050 | 0.00052 |
| L-loop | 3 | 2.23 / 2 | 1,599 / 1,308 | 244 | 0.16 | 0.00051 | 0.00053 |

## Guard firings

Counted per turn from what the model was shown (`guardCounts` in
`bench/reliability/arms.go`; arm C now appends the sandbox's notices the way
agentloop does).

| | C-state | L-loop |
|---|---:|---:|
| `state cannot be replaced` | 0 | 0 |
| script refused for declaring its own `state` | 0 | 0 |
| NOTICE: Map / Set / function in state | 0 | 0 |
| runs where any of these fired | 0 | 0 |

The transcripts agree: no reply assigns `state =` or `globalThis.state =`, and
none declares a `state`. 20 C runs and 17 L runs build a `new Map` or
`new Set`, every one a local used inside the script; scripts that keep data
write `state.x = …` (88 C runs, 78 L runs). Whether this is the new prompt
steering models away from replacement or these tasks never inviting it cannot
be told apart: step 1's transcripts were not kept.

## What this does not show

- **Whether the guard helps.** It never fired, so this run shows only that it
  costs nothing when it is not needed. The patterns it guards against
  (`state = rows`, `let state`, a Map in state) came from the research note on
  longer scripts ([script-execution-patterns](../research/script-execution-patterns.md));
  these ten tasks are small and rarely need state at all.
- **Prompt and guard together.** Both changed at once; this cannot say which
  one is responsible for anything, and there was nothing to attribute.
- **Same library otherwise? No.** Step 1 ran agentloop and sandbox at
  `8b542be`; step 3 runs at PR #34's head `637738e`, which also includes what
  main gained since (bounded state, cancellable scripts, agentrun's ask
  timeout). Arm L's comparison is the sum of all of it; arm C differs only by
  the sandbox and its own two prompt lines.
- **Pairing across days.** Pairs match model, task and repetition number, not
  the same random draw; the hosts can drift between 2026-11-27 and 2026-12-01.
  No infrastructure errors this time (step 1: 45 repeated).
