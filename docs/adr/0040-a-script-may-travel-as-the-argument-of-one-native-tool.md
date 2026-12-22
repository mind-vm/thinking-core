# ADR-0040: A script may travel as the argument of one native tool

- **Status:** Exploring
- **Confidence:** Low — measured with bench agents outside the loop; nothing of it is built in the loop yet
- **Decided:** 2026-12-22
- **Last reviewed:** 2026-12-22
- **Consumers:** the `agentloop` CLI and codeit (planned) first; any host of
  `agentloop` whose model and endpoint support tool calling

## Context

[ADR-0004](0004-code-as-action.md) decides two things as one: the model acts by
writing JavaScript, and the script travels as a fenced block in the reply text.
The first holds up. The second is where runs get lost
([bench step 3](../bench/03-action-channel.md)):

- Models fall back to the tool-call markup they were trained on. We rewrite it
  with adapters, one family at a time, and correct the rest.
- Nothing ends a text reply at the action. GLM wrote tool calls, invented
  "the tests pass" and called `answer()` in one reply; the loop ran the answer.
- Old scripts are elided ([ADR-0006](0006-elide-stale-code-per-run.md)). Models
  copy the placeholder back, and each rewrite of the history ends the
  provider's cached prefix there.

On coding tasks a bench agent with one native `javascript` tool solved as many
as the CLI (47 of 48 each), with no corrections against 11 and about half the
uncached prompt tokens. Its prompt was also shorter, so not all of that is the
channel. On data tasks with small models the channels did not differ clearly.

## Decision

**The model still has exactly one tool, the sandbox. A run may offer it
natively, as `javascript({code})`, instead of asking for a fence.** Capabilities
stay functions inside the script; they never become tools.

- **`Config.Channel`: `ChannelText` (the default) or `ChannelTool`.** Not a
  seam: the prompt, the parser and the replay have to agree, and an application
  could only break that. The host chooses, per model.
- **`llm.Client` keeps its methods.** `CompletionRequest` gains `Tools`,
  `CompletionResponse` and `Message` gain `ToolCalls`, `Message` gains
  `ToolCallID`. Wrappers that pass the structs through keep working. `llm/tape`
  records the new fields and omits them when empty, so old tapes keep their
  hashes.
- **The step log does not change shape.** An `execute_js` step stores the
  script, as now. The channel only decides how steps are *rendered*, so a
  session can change model or channel between runs. The call id is derived from
  the step's `Seq`, never the provider's: any process rebuilds the same prompt,
  and there is nothing new to store.
- **A call and its result are one unit.** The history window, the budget trim
  and the compaction split never separate them; a call without a result, or a
  result without a call, is rendered as text. Hosts differ: Ministral's answers
  an orphaned result with HTTP 400.
- **One script per turn stays.** If a reply carries several calls, the first
  runs and only it is stored, so the model sees that the others never happened.
- **A fence still counts.** On `ChannelTool` the loop takes the native call
  first, then a fence, then the `ReplyAdapter`. A host that silently drops
  `tools` degrades to what we have today.
- **Scripts are not elided on `ChannelTool`.** History only grows at its end, so
  the cached prefix survives; the context budget and compaction bound it. The
  `state` digest stays a last, unstored message.
- **`answer()` stays**, because a large result must reach the user without
  passing through the model. A reply with no call also ends the run. With
  `RequireScript`, it does so only once a script has run.

## Consequences

**Buys.** The provider separates prose from action, so there is less to parse
and correct, and generation normally stops at the call. The three properties
JavaScript was chosen for are untouched: the sandbox and its gate, data that
stays out of the prompt, and small models that can use it.

**Costs.**
- Two renderings of one log, each needing its own golden prompts.
- Long runs resend old scripts. That is cheap where prefixes are cached and not
  where they are not.
- Native calls fail in ways text cannot: a host could not parse gpt-oss's
  arguments and returned HTTP 400 in 4 of 24 gpt-oss runs. The client's existing
  fallback from `Stream` to `Complete` is one retry; after that the run fails.
- Script text arrives as argument deltas, which `onChunk` does not carry. A UI
  that shows code as it is written needs that added.

## Build order and gate

1. `llm` and `llm/tape`: the fields, streamed argument deltas, tests against
   canned frames.
2. `agentloop`: rendering, parsing, the pairing rule, golden prompts for both
   channels, resume through `Loop.Step`.
3. CLI: `--channel text|tool`.
4. Measure the real loop, text against tool, on `quick.txt` and the data tasks.

`ChannelTool` becomes the CLI default only for models where step 4 shows no
fewer solved tasks, no more false successes, and fewer uncached prompt tokens.
The library default stays text.

## What would change our mind

- **The gain disappears in the real loop.** Then the bench agent's short prompt
  was the cause, and shortening ours is the cheaper fix.
- **Runs of 15 or more turns cost more without elision than with it.** Then
  elision returns on this channel, at compaction points instead of every turn.
- **A target model corrupts long scripts as JSON arguments**, as Gemini Flash
  once did (ADR-0004). It stays on text.

## Cost of change

Low until step 3: additive fields and an option whose default changes nothing.
After that the `llm` fields are public API. Dropping the text channel would be
expensive and is not proposed: it is what works on any endpoint.

## Open

- Ending on prose or on `answer()`. In the bench, agents that read their result
  before replying never lost the asked-for form. The loop already holds an
  `answer()` whose script also logged; whether to hold short answers that logged
  nothing is a separate measurement.
- Gemini's thought signatures on tool calls. The probe below did not cover them.

## Revisions

- 2026-12-22 — Written. Probed before writing: seven models (GLM-5.3 Flash,
  DeepSeek V4.1 Flash, gpt-oss-20b, Qwen3.5-9B, Ministral-8B, Gemma-4-26B,
  Gemini 3.5 Flash-Lite) accept a history with call ids we made up and a user
  message after the tool result, one request per case.
