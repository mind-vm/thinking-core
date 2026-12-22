# Step 3 — the channel a script travels on, and why runs fail

Measured 2026-12-22. Every request and reply of every run marked "traced" is
kept in `bench-results/2026-12-22/` (local, not in git); each `failures.md`
there links one readable trace per failed run.

## Verdict

**Keep JavaScript and the sandbox. Move the script from a fenced block in the
reply to the argument of one native tool, and keep the fence for models or
hosts without tool calling.**

- On coding tasks the native channel solved as many as today's CLI, lost no
  reply, and sent about half the uncached prompt tokens.
- On data tasks with small models it was at least as good. It was best when
  the model read its result before answering.
- Prompt wording did not fix the common failures. Three attempts, none better.

## Coding: four agents, same host functions

Eight Aider polyglot Go exercises ([`quick.txt`](../../bench/coding/quick.txt)),
GLM-5.3 Flash and DeepSeek V4.1 Flash, three repetitions, 48 runs per row,
through a proxy that waited out rate limits. An earlier attempt without it lost
runs to HTTP 429 and is discarded. Traced.

| agent | solved | false success | corrections | prompt tokens not cached, mean | output tokens, mean |
|---|---:|---:|---:|---:|---:|
| CLI today (fence, old scripts elided) | 47 | 1 | 11 | 8,109 | 3,463 |
| fence, full history | 44 | 3 | 21 | 5,106 | 5,994 |
| **`javascript` as one native tool** | **47** | 1 | **0** | **3,962** | **2,459** |
| separate tools, no JavaScript | 44 | 1 | 0 | 4,042 | 2,437 |

The solved counts do not differ beyond chance; tokens and lost replies do.
The last three rows are a throwaway agent with a shorter prompt than the CLI's,
so part of the CLI's extra tokens is its prompt and not its channel. The tasks
were picked for having gone wrong in the CLI before.

What the fence costs, from 1,169 recorded CLI replies: 72 ran nothing. Causes
are native tool-call markup the adapter cannot read, a fence inside
`answer()`'s own string, prose, and 15 copies of the placeholder that stands in
for an elided script. The worst case is `food-chain`: GLM wrote a whole session
into one reply, tool calls and "the tests pass" included, and the harness ran
the `answer()` at its end. The tests failed.

## Data: small models

The eight tasks of [step 2](02-retrieve-join-compute.md) on gpt-oss-20b,
Qwen3.5-9B, Ministral-8B and Gemma-4-26B (OpenRouter), two batches of three
repetitions, 192 runs per row.

| agent | right | lost the asked-for form | prompt tokens, median / mean | turns, mean |
|---|---:|---:|---:|---:|
| **`js-tool`**: native tool, reads the result, then replies | **168 (88%)** | **0** | 2,694 / 7,614 | 3.4 |
| `js-tool-answer`: native tool, `answer()` in the script | 156 (81%) | 12 | 1,063 / 4,795 | 2.1 |
| `state`: fence, bare driver | 153 (80%) | 15 | 1,028 / 3,672 | 2.2 |
| thinking-core: fence, agentloop | 151 (79%) | 6 | 2,374 / 3,710 | 2.4 |

The lead of `js-tool` is suggestive, not settled: p = 0.03 against
thinking-core, 0.05 against `state`, 0.12 against `js-tool-answer`, not
corrected for three comparisons. It costs about twice the prompt tokens. It
also depends on the model: Gemma did best with the agentloop (48/48 against
41/48).

`js-tool` differs from `js-tool-answer` in one thing: it has no `answer()`, so
the model reads what its script logged and then writes the reply. That costs a
turn. It is also why it never lost the asked-for form.

## Why the data runs failed

All 72 failures of one traced batch (288 runs without `js-tool`), by cause:

| runs | cause | where |
|---:|---|---|
| 20 | read only the first page of a list and computed from it | model; the harness said nothing |
| 17 | right value, wrong form: `answer([...])` for `{"top": [...]}` | `answer()` ends the run unread |
| 15 | another wrong script | model |
| 11 | no answer: turn cap, empty replies, timeout, upstream error | mixed |
| 5 | a script without its fence was taken as the final answer | fence |
| 4 | the host could not parse gpt-oss's tool call (HTTP 400) | native channel, host |

## Prompt wording that did not help

| change | before | after |
|---|---:|---:|
| `answer()`: "result is your whole reply, in exactly the form they asked for" | 233/288 | 221/288 |
| the same wording again, traced | | 216/288 |
| two persona lines: loop to `total_pages`; keep the outer keys | 313/384 | 303/384 |

Both causes were named in the prompt and stayed as common as before. The task
already states the form, and the persona already said "Fetch every page you
need".

## Next

1. Native `javascript` tool in the core as a second channel beside the fence.
   `llm.Client` has no tool surface yet, so this is an ADR, not a patch.
2. Let the runtime say what the prompt could not: a list result whose further
   pages were never requested, and a short `answer()` nobody has read, go back
   to the model once. Not measured yet.
3. Retry on a host's "failed to parse tool call"; fall back to the fence.
4. Not covered here: large repositories, where one script can bundle many reads.
