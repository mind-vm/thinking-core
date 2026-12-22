// Package llm is the LLM client interface agentloop's ai()/aiJSON()
// sandbox capability calls against, and what drives the agent loop's
// own turn-taking.
package llm

import (
	"context"
	"encoding/json"
)

// Message is one turn of a chat completion request.
type Message struct {
	Role    string // "system", "user", "assistant" or "tool"
	Content string

	// ToolCalls are the native calls an assistant message made. Each has to
	// be answered by a "tool" message before the next assistant message, and
	// a "tool" message needs its call before it: some hosts reject the whole
	// request otherwise (Ministral's, HTTP 400).
	ToolCalls []ToolCall
	// ToolCallID names the call a "tool" message answers.
	ToolCallID string

	// ThoughtSignatures are opaque tokens a reasoning model attached to
	// an assistant reply (Gemini 3's thought signatures, carried by
	// OpenAI-compatible proxies in provider_specific_fields). They are
	// sent back with the message unchanged. Gemini 3 needs them across
	// turns: without them it loses its reasoning thread, and after a few
	// turns starts replying with nothing, or with a call to a function
	// it was never offered.
	ThoughtSignatures []string
}

// Tool is a function offered to the model on the provider's own tool
// channel.
type Tool struct {
	Name        string
	Description string
	// Parameters is the arguments' JSON Schema. It is raw JSON so that the
	// request, and with it the provider's cached prefix, is the same bytes
	// every time.
	Parameters json.RawMessage
}

// ToolCall is one native call. Arguments is the JSON text as the model
// wrote it, which is not guaranteed to parse. ID need not be the provider's:
// a history may carry ids its owner made up, as long as call and result agree.
type ToolCall struct {
	ID        string
	Name      string
	Arguments string
}

// CompletionRequest is one call to Client.Complete or Client.Stream.
type CompletionRequest struct {
	Messages    []Message
	Model       string // empty uses the client's configured default
	Temperature *float64
	MaxTokens   *int
	// Tools offers functions natively. A Client that cannot offer them may
	// ignore the field, so a caller must be able to read a reply without
	// calls.
	Tools []Tool
	// OnToolCall, when set, is told by Stream what arrives of the calls, as
	// onChunk is of the content. It sits here and not in Stream's signature
	// so that every existing Client still is one; a Client that ignores it
	// loses the live view and nothing else.
	OnToolCall func(ToolCallDelta)
}

// ToolCallDelta is one more piece of a native call.
type ToolCallDelta struct {
	// Index is the call's position in CompletionResponse.ToolCalls.
	Index int
	// Name is the function's name, on every delta once the upstream sent it.
	Name string
	// Arguments is what this delta adds to the call's JSON text. It can end
	// anywhere, in the middle of an escape too.
	Arguments string
}

// CompletionResponse is what a completion call returns.
type CompletionResponse struct {
	Content      string
	Model        string
	InputTokens  int
	OutputTokens int

	// ToolCalls are the native calls the model made, in order. Content is
	// often empty beside them, which is not an empty reply.
	ToolCalls []ToolCall

	// Reasoning is the model's thinking, when the upstream returns it
	// (reasoning_content or reasoning). Empty for models that hide it.
	Reasoning string
	// FinishReason is why generation stopped, verbatim from the
	// upstream ("stop", "length", "content_filter", …). "length" on an
	// empty Content means thinking spent the output budget.
	FinishReason string
	// ReasoningTokens is the part of OutputTokens spent thinking, when
	// the upstream reports it.
	ReasoningTokens int
	// CachedTokens is the part of InputTokens the upstream served from
	// its prompt cache (billed at a lower rate), when it reports it.
	CachedTokens int
	// ThoughtSignatures are the reply's opaque reasoning tokens, to be
	// stored on the assistant Message and sent back; see
	// Message.ThoughtSignatures.
	ThoughtSignatures []string
}

// Client is what the ai()/aiJSON() sandbox capability, and the agent
// loop's own turn-taking, call against.
type Client interface {
	Name() string
	Complete(ctx context.Context, req CompletionRequest) (CompletionResponse, error)
	// Stream delivers content deltas through onChunk as they arrive and
	// still returns the full accumulated response — "best-effort
	// incremental, full response always". Tool-call arguments are not
	// content: they go to req.OnToolCall and into the response. A caller that doesn't care
	// about incremental output can pass a nil onChunk and just use the
	// return value.
	Stream(ctx context.Context, req CompletionRequest, onChunk func(chunk string)) (CompletionResponse, error)
}
