# Step 2 — retrieve → join → compute: code against tool calls

Measured 2026-11-29 with [`bench/`](../../bench/README.md): 720 runs, five
agents × six models × eight tasks × three repetitions, $4.90 in all. Raw
results: [`bench/results/step2/`](../../bench/results/step2/), one directory
per model with `results.jsonl` and `summary.md`.

## Verdict

**On the work the library is for — paging, joining and aggregating hundreds
to thousands of rows from a CRM, billing and usage — every code-as-action
agent answers 97–99% of the tasks right on six cheap models; plain tool
calling answers 46%, at 65× the cost per right answer.**

- **Code over tool calls, decisively.** thinking-core passes 139 of 144,
  tool calling 66 (75 pairs only thinking-core got right, 2 only tool calling,
  p < 0.001). The gap holds on every model: tool calling's best is DeepSeek
  V4.1 Flash with 19 of 24, its worst Gemini 3.5 Flash-Lite with 3.
- **Tokens decide the cost, not the price list.** The median tool-calling
  run sent 47k prompt tokens, the mean 121k, the largest 757k; thinking-core's
  median is 2.5k. Per right answer that is $0.067 against $0.0010.
- **How data carries does not matter here.** `script` (nothing carries),
  `state` and `data` are 98–99%, within noise of each other and of
  thinking-core (p ≥ 0.45). Every task fits in one script that pages, joins
  and sums in a loop; there is nothing to carry. Step 1's one carry task
  ([01-reliability.md](01-reliability.md)) is where it mattered.
- **The loop costs a little prompt and buys nothing measurable here.**
  thinking-core's median prompt is 2.5k against the bare `state` driver's
  1.0k, for the same pass rate (139 against 142, p = 0.45).

## Agents

The same tools, defined once, reached as `require('mcp/data')` by the code
agents and as native tools by the baseline ([bench/README.md](../../bench/README.md)).

| agent | what it is |
|---|---|
| thinking-core | `agentloop.Loop` with default prompts and `ext.MCPPack` |
| state | bench/reliability's driver, global `state` shown as its shape (the library's protocol without the library) |
| data | the same driver, a global `data` shown with its values every turn |
| script | the same driver, nothing carried between scripts |
| tool-calling | the plain native function-calling loop; every result stays in the conversation |

All get the same persona, user message, 20-turn cap and 10-minute run
timeout. Models: DeepSeek V4.1 Flash, GLM-5.3 Flash, Qwen3.6-35B-A3B,
gpt-oss-20b, Devstral Small, Gemini 3.5 Flash-Lite, on Eden AI's EU endpoint
with zero data retention. Fixture seed 1.

## Correct answers by agent and model

| agent | qwen3.6 | gpt-oss-20b | devstral | glm-5.3 | deepseek-v4.1 | gemini-3.5-lite | all (95% CI) |
|---|---:|---:|---:|---:|---:|---:|---:|
| thinking-core | 24/24 | 24/24 | 21/24 | 23/24 | 23/24 | 24/24 | **97%** (92–99) |
| state | 24/24 | 23/24 | 23/24 | 24/24 | 24/24 | 24/24 | **99%** (95–100) |
| data | 24/24 | 23/24 | 24/24 | 24/24 | 22/24 | 24/24 | **98%** (94–99) |
| script | 23/24 | 24/24 | 24/24 | 23/24 | 24/24 | 24/24 | **99%** (95–100) |
| tool-calling | 17/24 | 5/24 | 5/24 | 17/24 | 19/24 | 3/24 | **46%** (38–54) |

## By task

18 runs per cell (six models × three).

| task | shape | thinking-core | state | data | script | tool-calling |
|---|---|---:|---:|---:|---:|---:|
| lookup | one call, the control | 18 | 18 | 18 | 18 | 17 |
| pro_signups_2025 | three pages, filter, count | 17 | 18 | 18 | 18 | 13 |
| overdue_de | join, filter, sum | 15 | 18 | 18 | 17 | 6 |
| top_enterprise_h1 | join, group, top 5 over ~1k invoices | 17 | 18 | 18 | 18 | 9 |
| manager_march | eight pages, join, argmax | 18 | 16 | 18 | 18 | 4 |
| top_feature_march | ~1,400 events, ~100 KB of JSON | 18 | 18 | 17 | 18 | 3 |
| free_api_q2 | join, filter, top 3 | 18 | 18 | 18 | 17 | 5 |
| overdue_enterprise_usage | three-source join | 18 | 18 | 16 | 18 | 9 |

The control behaves as it should: on `lookup` every agent is right, and tool
calling, with one round-trip and no join, is not worse. The gap opens with the
first join and is widest where the data is largest.

## Effort and cost

| agent | median turns | median prompt tok | mean prompt tok | median completion tok | $ all runs | $ per right answer |
|---|---:|---:|---:|---:|---:|---:|
| thinking-core | 2 | 2,488 | 2,501 | 478 | 0.142 | 0.00102 |
| state | 1 | 962 | 1,579 | 409 | 0.105 | 0.00074 |
| data | 1 | 992 | 2,637 | 386 | 0.149 | 0.00105 |
| script | 1 | 943 | 1,679 | 448 | 0.114 | 0.00081 |
| tool-calling | 4 | 46,943 | 120,567 | 2,744 | 4.392 | 0.06655 |

Tool calling is 90% of the run's cost. Its largest prompts per task:
757k tokens on `top_enterprise_h1`, 487k on `free_api_q2`, 481k on
`overdue_de`.

## Why it is so

**Tool calling counts and sums in the model's head, and gets it wrong.** 65
of its 78 failures are a wrong answer from a run that fetched everything:
`overdue_de` with 21 invoices where there are 29, `pro_signups_2025` with 48
customers where there are 42 (three times the same 48 from Gemini), a wrong
top customer from ~1k invoices. The rows were all in the conversation; reading
hundreds of them and keeping a running total is not something these models do
reliably. A script does it with `filter` and `reduce`.

**Paging costs a round-trip each, and every page stays.** `manager_march`
needs eight pages of customers before the join: a tool-calling run pays a
turn per page, and from then on every prompt re-sends every row. 9 runs hit
the 20-turn cap, 3 the 10-minute timeout (two Devstral runs at 37k tokens, one
GLM call on the 100 KB usage result that never returned — the bench cannot
tell a slow host from a prompt too large to answer in time).

**The code agents' failures are slips, not the mechanism.** 12 of 576 code
runs failed, spread over all four agents and five models: a wrong argmax, a
missing key in the JSON, a total of 29 cents (Devstral answered the count
where the sum was asked, twice), an answer that was prose about calling
`answer()` instead of the call. None is a lost carry or a protocol failure.

**`data` was supposed to part from `state` on the large results, and did
not.** Models keep the raw rows in local variables and put only the results
in `data`, so its shown values stay small (mean prompt 2.6k against 1.6k).
Step 1's 240-order carry task is where `data` paid for showing values; here
nothing large is carried.

## What this does not show

- **No aggregate tools.** The API has no `sum_usage_by_feature`; one would
  make several tasks trivial for tool calling. That is a real design option
  this comparison leaves out, by design of the bench.
- **`query_usage` is unpaginated** and returns ~100 KB for March; a paged API
  would trade that prompt for more round-trips.
- **No calculator for the baseline.** Plain tool calling is what is measured;
  a baseline with a code tool is a different, stronger comparison.
- **One prompt per side**, the library's defaults against a short persona.
- **Infrastructure.** One tool-calling run (Devstral, `lookup`) ended in a
  gateway rate limit and counts as a failure under the bench's rule that
  errors are results; without it tool calling is 66 of 143.
- **Three repetitions per cell**, so per-model differences inside the code
  agents (21 to 24 of 24) are not significant.

## What it means for the records

- [ADR-0004](../adr/0004-code-as-action.md): the comparison it asked for, on
  the workload it argues from, now exists and favours code by 97% to 46%.
- [ADR-0017](../adr/0017-scripts-keep-data-in-state.md): unaffected — the
  carry does not matter when one script does the work.
- [ADR-0003](../adr/0003-a-bounded-work-horse.md): the niche it names, and its
  "a fast, cheap model is the intended default", hold on six cheap models.
  What keeps it `Revisiting` — whether the harness holds on repository work —
  is not what this bench measures.
