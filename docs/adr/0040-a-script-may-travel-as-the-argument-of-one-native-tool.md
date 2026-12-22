# ADR-0040: A script may travel as the argument of one native tool

- **Status:** Exploring
- **Confidence:** Low — measured on two models and small coding tasks; large repositories and other models are open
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
- **Only the edges know the channel.** A native call is turned into the reply a
  text model would have written before it is stored; the conversation is turned
  into calls and results after rehydration, compaction and the token budget. The
  step log, a `Compactor` and a resumed run see one form, so a session can
  change model or channel between runs, and nothing new is stored.
- **A call and its result are one unit**, because the pair is made last, from
  what the trims left. Hosts differ here: Ministral's answers an orphaned result
  with HTTP 400. A result with nothing in it gets a short text.
- **The call id is the message's position**, never the provider's id. It holds
  while the conversation only grows, which is while the cached prefix does. It
  names nothing in the log.
- **One script per turn stays.** If a reply carries several calls, the first
  runs and only it is stored, so the model sees that the others never happened.
  Sandbox functions called as if they were tools become one script.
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
- The reply does not stream: prose cannot be told from a final answer until the
  reply ends. The script does, as `script_chunk` events, from the argument
  deltas `llm.CompletionRequest.OnToolCall` reports. How live that is depends
  on the host: on Melious, GLM's arrive in many pieces and DeepSeek's in one.

## Build order and gate

1. `llm` and `llm/tape`: the fields, calls assembled from a stream, tests
   against canned frames.
2. `agentloop`: rendering, parsing, the pairing rule, golden prompts for both
   channels, resume through `Loop.Step`.
3. CLI: `--channel text|tool`.
4. Measure the real loop, text against tool, on `quick.txt` and the data tasks.

`ChannelTool` becomes the CLI default only for models where step 4 shows no
fewer solved tasks, no more false successes, and fewer uncached prompt tokens.
The library default stays text.

**Result (2026-12-22):** GLM-5.3 Flash and DeepSeek V4.1 Flash meet it on coding
tasks, with the CLI's two guard rules on
([bench step 3](../bench/03-action-channel.md#the-real-loop)); the CLI uses
`tool` for them when `--channel` is not given. For GLM that rests on both rounds
together (98 of 100 against 97); in the larger one alone it solved 74 of 76
against 76. The data tasks ran only on the bench's own agent, not on the real
loop. `--json-stream` and `serve` stay on text, because the reply does not stream on
`tool`; `--replay` follows the tape.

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
- 2026-12-22 — Steps 1 to 3 built. The draft rendered native messages from the
  steps and gave ids from `Seq`, which would have taught compaction, the budget
  trim and every custom `Compactor` a second message form. Translating at the
  edges needs none of that.
