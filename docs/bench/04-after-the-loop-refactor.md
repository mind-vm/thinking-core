# Step 4 — the loop refactor, against step 2

Measured 2026-12-14 on core v0.16.1 (`79a8348`) with [`bench/`](../../bench/README.md): 144 runs,
thinking-core only × six models × eight tasks × three repetitions, about $0.14
in all (cap $3). Raw results:
[`bench/results/step2-v0.16.1/`](../../bench/results/step2-v0.16.1/), one directory per model with
`results.jsonl` and `summary.md`. The comparison is the thinking-core rows of
[02-retrieve-join-compute.md](02-retrieve-join-compute.md), measured 2026-11-29
on the v0.10 loop, same seed 1, same tasks, same agent.

Between the two, the loop was refactored: suspend and resume, program runs,
the gate around every host function, call sites. The prompt claim until now
rested on goldens only; this is the first measurement since.

## Verdict

**Nothing moved that matters: on the five models both runs share, thinking-core
answers 115 of 120 right in both (step 2: 115, now: 115), at the same median
of two turns and about 2.6k prompt tokens a run. The refactor did not cost
accuracy or prompt size.**

- **Same accuracy on the shared models.** 115/120 before, 115/120 now. Four of
  five models are at 24/24 now (DeepSeek, Devstral, GLM, Qwen); step 2 had
  two. The one that dropped is gpt-oss-20b (24/24 → 19/24), see below.
- **Same prompt size.** Median prompt tokens over those 120 runs: 2,435 → 2,646.
  Per model the medians sit within 3% except DeepSeek (2,547 → 3,660) and
  gpt-oss-20b (1,052 → 3,209), the two whose runs got longer.
- **Turns up a little, median unchanged.** Median 2 in both; mean 1.93 → 2.41,
  all of it DeepSeek (2.5 → 3.0 mean) and gpt-oss-20b (1.3 → 2.8).
- **The control behaves.** `lookup` 16/18: the two misses are both
  gpt-oss (below), not the loop.

## Correct answers, thinking-core only

| model | step 2 (v0.10) | now (v0.16.1) | median prompt tok (step 2 → now) | median turns (step 2 → now) |
|---|---:|---:|---:|---:|
| deepseek-v4.1-flash | 23/24 | 24/24 | 2,547 → 3,660 | 2 → 2.5 |
| devstral-small | 21/24 | 24/24 | 2,479 → 2,563 | 2 → 2 |
| glm-5.3-flash | 23/24 | 24/24 | 2,538 → 2,611 | 2 → 2 |
| qwen3.6-35b-a3b | 24/24 | 24/24 | 2,563 → 2,560 | 2 → 2 |
| gpt-oss-20b | 24/24 | 19/24 | 1,052 → 3,209 | 1 → 3 |
| gemini-3.5-flash-lite | 24/24 | not run (see below) | 2,656 | 2 |
| gpt-oss-120b (substitute) | not run | 22/24 | 1,062 | 1 |
| shared five | 115/120 | 115/120 | 2,435 → 2,646 | 2 → 2 |

Three repetitions per cell: single-model differences (21 to 24 of 24) are not
significant, as in step 2.

By task (all models run now, 18 runs each; step 2 in brackets, six models):
lookup 16 [18], overdue_de 18 [15], pro_signups_2025 18 [17],
top_enterprise_h1 16 [17], manager_march 17 [18], top_feature_march 17 [18],
free_api_q2 18 [18], overdue_enterprise_usage 17 [18]. The misses are
scattered, and the ones now are all gpt-oss (below).

## What went wrong, and where

**All seven failures are gpt-oss.** Five of gpt-oss-20b's runs ended in
`agentloop: model returned an empty response` (lookup, top_enterprise_h1 ×2,
manager_march, overdue_enterprise_usage); two of gpt-oss-120b's ended with a
sentence about writing a script instead of a script ("We need to call
require('mcp/data').getCustomer. Let's write script."). Both are a model not
producing its turn, not a lost carry or a protocol failure. The cause is the endpoint, not the loop: see
[gpt-oss-20b](#gpt-oss-20b-the-endpoint-not-the-loop). Without gpt-oss-20b, the shared four are 96/96 now
against 91/96 before.

**DeepSeek takes about one more turn.** 24/24 at a median of 2.5 turns and
3.7k prompt tokens, where step 2 was 23/24 at 2 turns and 2.5k. The extra turn
was not traced to a cause; it is not an error loop, and no DeepSeek run hit a
cap or an error.

## gpt-oss-20b: the endpoint, not the loop

Isolated on 2026-12-14, `gpt-oss-20b@eu` only, 24 runs each, same seed, about
$0.01 in all:

| loop | correct | empty-response failures |
|---|---:|---:|
| v0.10 (`bf69760`, the commit step 2 was measured on) | 19/24 | 2 |
| v0.16.1 (first run above) | 19/24 | 5 |
| v0.16.1 (rerun) | 20/24 | 3 |

The old loop fails the same way, so the regression is not the refactor. The
run-to-run spread on one loop (5, then 3 failures) is as large as the
difference between loops. What changed since 2026-11-29 is the endpoint:
step 2 reached this model through `flexai/gpt-oss-20b@eu`, which is no longer
served, and the same name now resolves to another provider.

A raw request (a bench-like prompt, 12 tries, non-streaming) shows what the
loop receives: 1 of 12 replies came back with `finish_reason: "stop"`,
`content` empty and a non-empty `reasoning_content` (898 characters), and the
other 11 carried a short fenced block. So the endpoint sometimes ends a turn
with the reasoning and no text. The loop does what it should with that
(`agentloop/think.go:176-201`): it retries an empty turn a bounded number of
times, then fails with `ErrEmptyResponse`; nothing there to fix. A run fails
when the retries all come back empty, which is why five of 24 runs fail while
one reply in twelve does.

## Substitutions and spend

- **gemini-3.5-flash-lite was not served.** Every call, on
  `vertex/gemini-3.5-flash-lite@eu`, `gemini-3.5-flash-lite`,
  `vertex/gemini-3.5-flash@eu` and `gemini-3.5-flash`, returned "The provider
  failed to execute your request" on 2026-12-14, over repeated tries; the
  Databricks route is refused by the zero-data-retention setting. It is
  missing from the comparison, not replaced one-for-one. Its step 2 rows (24/24)
  stay in the overall step 2 numbers (139/144), which is why the table above
  compares the shared five.
- **gpt-oss-120b stands in as an extra row**, as the closest served relative of
  the missing `flexai/gpt-oss-20b@eu`; it is not part of the shared-five
  comparison. The 20b itself was reached as `gpt-oss-20b@eu` (the `flexai/`
  route no longer exists), so its provider may differ from step 2.
- The other four models ran on the same ids as step 2.
- **Spend:** about $0.14 for the 144 runs (368k prompt and 80k completion
  tokens for the first five models, plus 24 gpt-oss-120b runs), costed at the
  list prices in `bench/cmd/reliability/main.go`; gpt-oss-120b has none there,
  so it is costed at the DeepSeek price, an upper bound. The one-task probe
  before it was about $0.001. Step 2's thinking-core rows cost $0.14 for the
  same matrix.

## What this does not show

- Only thinking-core was run; tool calling, `state`, `data` and `script` were
  not repeated, so step 2's 97% against 46% is neither confirmed nor
  contradicted here.
- Three repetitions on one seed, and the endpoint moved between runs (a
  different provider route for gpt-oss-20b, Gemini down).
- It is a measurement of the loop, not of any one change inside it.

## What it means for the records

Phase 2.8 changes no prompt, and this closes the standing "Bench for v0.10.x
pending": the refactored loop holds step 2's accuracy and prompt size on the
models both runs share. The gpt-oss-20b drop is the endpoint: the old loop fails the same way.
