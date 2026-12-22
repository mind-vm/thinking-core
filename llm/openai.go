package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// NewOpenAI builds a Client against any OpenAI-wire-compatible
// /chat/completions endpoint: OpenAI itself, OpenRouter, EdenAI,
// Groq, together.ai, a local vLLM/Ollama server, and most other hosted
// or self-hosted LLM gateways speak this same protocol.
const (
	defaultBaseURL   = "https://api.openai.com/v1"
	defaultChatModel = "gpt-4o-mini"
)

// Config configures the OpenAI-compatible client.
type Config struct {
	APIKey string
	// TokenSource, when set, supplies the bearer token per request in
	// place of APIKey, for providers whose credentials expire (Vertex AI
	// via GoogleWIF).
	TokenSource     TokenSource
	ChatModel       string
	BaseURL         string
	ReasoningEffort string
	// Headers carries extra request headers some gateways require or
	// recommend — e.g. OpenRouter's optional HTTP-Referer / X-Title.
	Headers map[string]string
	// HTTPClient is optional; nil builds one whose only limit is
	// IdleTimeout. A client passed here keeps its own Timeout, which caps
	// a whole call however steadily it streams — set none on it if a
	// thinking model's long answers are expected.
	HTTPClient *http.Client

	// IdleTimeout is the longest a call waits without receiving anything
	// from the upstream: for the response headers, and then between two
	// lines of a streamed body. A stream that keeps sending runs as long
	// as the caller's context allows. A non-streamed completion sends
	// nothing until it is done, so for Complete this is the whole call.
	// Zero uses DefaultIdleTimeout; negative disables it.
	//
	// It replaces a wall-clock cap on the request, which labs/codeloop
	// found cutting off calls that were working: a host producing 20
	// tokens a second takes minutes over a turn that thinks for a few
	// thousand, and a total cap cannot tell that from a host that has
	// stopped sending.
	IdleTimeout time.Duration

	// MaxRetries caps how many extra attempts a /chat/completions
	// request gets after its first one fails retryably — a transport
	// error, a 429, or a 5xx. Zero uses the package default (3);
	// negative disables retrying entirely.
	//
	// Retries happen before any of the response body is read, so a
	// streaming call never replays deltas the caller already saw.
	MaxRetries int

	// RetryBaseDelay is the wait before the first retry; each further
	// attempt doubles it, plus jitter, capped at 30s. A Retry-After
	// header from the upstream overrides both. Zero uses the package
	// default (500ms).
	RetryBaseDelay time.Duration
}

// ConfigFromEnv reads OPENAI_API_KEY / OPENAI_CHAT_MODEL / OPENAI_BASE_URL /
// OPENAI_REASONING_EFFORT / OPENAI_MAX_RETRIES.
//
//	OPENAI_API_KEY          — required to actually build a client.
//	OPENAI_CHAT_MODEL       — default "gpt-4o-mini"; override to match
//	                          whatever BaseURL expects (e.g.
//	                          "openai/gpt-4o-mini" on OpenRouter,
//	                          "google/gemini-2.5-flash" on EdenAI).
//	OPENAI_BASE_URL         — default the official OpenAI API; point this
//	                          at "https://openrouter.ai/api/v1",
//	                          "https://api.edenai.run/v3", or any other
//	                          OpenAI-wire-compatible host.
//	OPENAI_REASONING_EFFORT — optional ("low"|"medium"|"high"), caps
//	                          thinking on reasoning models.
//	OPENAI_MAX_RETRIES      — optional; retries after a failed attempt,
//	                          default 3. "0" disables retrying. A value
//	                          that isn't an integer is ignored.
func ConfigFromEnv() Config {
	cfg := Config{
		APIKey:          os.Getenv("OPENAI_API_KEY"),
		ChatModel:       envOr("OPENAI_CHAT_MODEL", defaultChatModel),
		BaseURL:         envOr("OPENAI_BASE_URL", defaultBaseURL),
		ReasoningEffort: os.Getenv("OPENAI_REASONING_EFFORT"),
	}
	// "0" has to mean "no retries", but Config's zero value means
	// "use the default" — so map an explicit 0 onto the negative
	// disable sentinel.
	if n, err := strconv.Atoi(os.Getenv("OPENAI_MAX_RETRIES")); err == nil {
		if n <= 0 {
			n = -1
		}
		cfg.MaxRetries = n
	}
	return cfg
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// DefaultIdleTimeout is Config.IdleTimeout's default: the longest a call
// waits in silence before it is abandoned.
const DefaultIdleTimeout = 5 * time.Minute

// ErrIdle reports a call abandoned because the upstream sent nothing for
// Config.IdleTimeout — a stalled host, as against a slow one.
var ErrIdle = errors.New("llm: the upstream sent nothing within the idle timeout")

// openAIClient implements Client against an OpenAI-wire-compatible
// POST {baseURL}/chat/completions endpoint.
type openAIClient struct {
	apiKey          string
	tokenSource     TokenSource
	baseURL         string
	chatModel       string
	reasoningEffort string
	headers         map[string]string
	http            *http.Client
	maxRetries      int
	retryBaseDelay  time.Duration
	idleTimeout     time.Duration // <= 0: no idle watchdog on a stream
}

// NewOpenAI builds a Client from cfg. Returns an error if both APIKey
// and TokenSource are empty — the caller decides what a missing key means for the run it's
// building (e.g. skip registering the "ai" capability).
func NewOpenAI(cfg Config) (Client, error) {
	if cfg.APIKey == "" && cfg.TokenSource == nil {
		return nil, errors.New("llm: OPENAI_API_KEY is not set")
	}
	idle := cfg.IdleTimeout
	if idle == 0 {
		idle = DefaultIdleTimeout
	}
	hc := cfg.HTTPClient
	if hc == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		if idle > 0 {
			transport.ResponseHeaderTimeout = idle
		}
		hc = &http.Client{Transport: transport}
	}
	maxRetries := cfg.MaxRetries
	switch {
	case maxRetries == 0:
		maxRetries = defaultMaxRetries
	case maxRetries < 0:
		maxRetries = 0
	}
	retryBaseDelay := cfg.RetryBaseDelay
	if retryBaseDelay <= 0 {
		retryBaseDelay = defaultRetryBaseDelay
	}
	return &openAIClient{
		apiKey:          cfg.APIKey,
		tokenSource:     cfg.TokenSource,
		baseURL:         strings.TrimRight(orDefault(cfg.BaseURL, defaultBaseURL), "/"),
		chatModel:       orDefault(cfg.ChatModel, defaultChatModel),
		reasoningEffort: cfg.ReasoningEffort,
		headers:         cfg.Headers,
		http:            hc,
		maxRetries:      maxRetries,
		retryBaseDelay:  retryBaseDelay,
		idleTimeout:     idle,
	}, nil
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func (c *openAIClient) Name() string { return "openai-compatible" }

func (c *openAIClient) Complete(ctx context.Context, req CompletionRequest) (CompletionResponse, error) {
	if len(req.Messages) == 0 {
		return CompletionResponse{}, errors.New("llm: complete: messages is empty")
	}
	model := orDefault(req.Model, c.chatModel)
	wire := chatRequest{
		Model:           model,
		Messages:        buildMessages(req.Messages),
		Tools:           buildTools(req.Tools),
		ReasoningEffort: c.reasoningEffort,
		Temperature:     req.Temperature,
		MaxTokens:       req.MaxTokens,
	}
	parsed, err := c.postChat(ctx, wire)
	if err != nil {
		return CompletionResponse{}, err
	}
	out := CompletionResponse{Model: model}
	parsed.fill(&out)
	return out, nil
}

// Stream runs a chat completion with stream:true over SSE, delivering
// content deltas to onChunk. Upstreams that reject the streaming request
// outright (a 4xx before any delta) fall back to Complete plus one
// trailing chunk, preserving "best-effort incremental, full response
// always" without the caller having to know which upstream it's talking
// to.
func (c *openAIClient) Stream(ctx context.Context, req CompletionRequest, onChunk func(string)) (CompletionResponse, error) {
	if len(req.Messages) == 0 {
		return CompletionResponse{}, errors.New("llm: stream: messages is empty")
	}
	model := orDefault(req.Model, c.chatModel)
	wire := chatRequest{
		Model:           model,
		Messages:        buildMessages(req.Messages),
		Tools:           buildTools(req.Tools),
		ReasoningEffort: c.reasoningEffort,
		Temperature:     req.Temperature,
		MaxTokens:       req.MaxTokens,
		Stream:          true,
		StreamOptions:   &streamOptions{IncludeUsage: true},
	}

	out, err := c.streamChat(ctx, model, wire, onChunk, req.OnToolCall)
	if err == nil {
		return out, nil
	}
	// A retryable status (429) has already exhausted its retries inside
	// doJSONPost — falling back to Complete would only spend the same
	// budget again against a limit that is still closed.
	var apiErr *apiError
	if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 && !isRetryableStatus(apiErr.StatusCode) {
		full, cerr := c.Complete(ctx, req)
		if cerr != nil {
			return full, cerr
		}
		if onChunk != nil && full.Content != "" {
			onChunk(full.Content)
		}
		wholeCalls(full.ToolCalls, req.OnToolCall)
		return full, nil
	}
	return CompletionResponse{}, err
}

func (c *openAIClient) streamChat(ctx context.Context, model string, wire chatRequest, onChunk func(string), onCall func(ToolCallDelta)) (CompletionResponse, error) {
	body, err := json.Marshal(wire)
	if err != nil {
		return CompletionResponse{}, fmt.Errorf("llm: stream marshal: %w", err)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	respBody, err := c.doJSONPost(ctx, "/chat/completions", body)
	if err != nil {
		return CompletionResponse{}, err
	}
	defer func() { _ = respBody.Close() }()

	// The watchdog is reset by every line the upstream sends, so it
	// fires only on silence; cancelling ctx aborts the blocked read.
	alive := func() {}
	if c.idleTimeout > 0 {
		watchdog := time.AfterFunc(c.idleTimeout, func() {
			cancel(fmt.Errorf("%w (%s)", ErrIdle, c.idleTimeout))
		})
		defer watchdog.Stop()
		alive = func() { watchdog.Reset(c.idleTimeout) }
	}

	out := CompletionResponse{Model: model}
	var content, reasoning strings.Builder
	var calls toolCallBuilder
	sawFrame := false
	var raw strings.Builder // non-SSE body, kept in case the upstream ignored stream:true
	scanner := bufio.NewScanner(respBody)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		alive()
		line := scanner.Text()
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			if !sawFrame && raw.Len() < 1024*1024 {
				raw.WriteString(line)
				raw.WriteString("\n")
			}
			continue
		}
		sawFrame = true
		data = strings.TrimSpace(data)
		if data == "" || data == "[DONE]" {
			continue
		}
		var chunk chatStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue // one malformed frame shouldn't kill the stream
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			return CompletionResponse{}, chunk.Error
		}
		if len(chunk.Choices) > 0 {
			choice := chunk.Choices[0]
			if delta := choice.Delta.Content; delta != "" {
				content.WriteString(delta)
				if onChunk != nil {
					onChunk(delta)
				}
			}
			reasoning.WriteString(choice.Delta.thinking())
			for _, tc := range choice.Delta.ToolCalls {
				i := calls.add(tc)
				if onCall != nil && tc.Function.Arguments != "" {
					onCall(ToolCallDelta{Index: i, Name: calls.calls[i].Name, Arguments: tc.Function.Arguments})
				}
			}
			if f := choice.Delta.ProviderSpecificFields; f != nil {
				out.ThoughtSignatures = append(out.ThoughtSignatures, f.ThoughtSignatures...)
			}
			if choice.FinishReason != "" {
				out.FinishReason = choice.FinishReason
			}
		}
		if chunk.Usage != nil {
			chunk.Usage.fill(&out)
		}
	}
	if err := scanner.Err(); err != nil {
		if cause := context.Cause(ctx); errors.Is(cause, ErrIdle) {
			return CompletionResponse{}, fmt.Errorf("llm: stream read: %w", cause)
		}
		return CompletionResponse{}, fmt.Errorf("llm: stream read: %w", err)
	}
	if !sawFrame {
		var parsed chatResponse
		if err := json.Unmarshal([]byte(raw.String()), &parsed); err != nil {
			return CompletionResponse{}, fmt.Errorf("llm: stream: no SSE frames and body not a completion: %w", err)
		}
		parsed.fill(&out)
		if onChunk != nil && out.Content != "" {
			onChunk(out.Content)
		}
		wholeCalls(out.ToolCalls, onCall)
		return out, nil
	}
	out.Content = content.String()
	out.Reasoning = reasoning.String()
	out.ToolCalls = calls.calls
	return out, nil
}

// wholeCalls reports calls that did not arrive in pieces.
func wholeCalls(calls []ToolCall, onCall func(ToolCallDelta)) {
	if onCall == nil {
		return
	}
	for i, c := range calls {
		onCall(ToolCallDelta{Index: i, Name: c.Name, Arguments: c.Arguments})
	}
}

type chatRequest struct {
	Model           string         `json:"model"`
	Messages        []chatMessage  `json:"messages"`
	Tools           []chatTool     `json:"tools,omitempty"`
	Temperature     *float64       `json:"temperature,omitempty"`
	MaxTokens       *int           `json:"max_tokens,omitempty"`
	ReasoningEffort string         `json:"reasoning_effort,omitempty"`
	Stream          bool           `json:"stream,omitempty"`
	StreamOptions   *streamOptions `json:"stream_options,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatStreamChunk struct {
	// Error is set on the frame a gateway sends instead of a completion
	// when it refuses a request it already answered with 200.
	Error   *StreamError `json:"error"`
	Choices []struct {
		Delta        replyMessage `json:"delta"`
		FinishReason string       `json:"finish_reason"`
	} `json:"choices"`
	Usage *usage `json:"usage"`
}

// replyMessage is a message or a stream delta. Upstreams disagree on
// where thinking goes: DeepSeek, vLLM and most open-weight hosts use
// reasoning_content, OpenRouter uses reasoning.
type replyMessage struct {
	Content          string `json:"content"`
	ReasoningContent string `json:"reasoning_content"`
	Reasoning        string `json:"reasoning"`

	ToolCalls []chatToolCall `json:"tool_calls"`

	ProviderSpecificFields *providerFields `json:"provider_specific_fields,omitempty"`
}

// providerFields is where LiteLLM-style proxies (Eden among them) put
// what the OpenAI shape has no field for. Gemini 3's thought signatures
// arrive here and are accepted back in the same place on an assistant
// message.
type providerFields struct {
	ThoughtSignatures []string `json:"thought_signatures,omitempty"`
}

func (m replyMessage) thinking() string {
	if m.ReasoningContent != "" {
		return m.ReasoningContent
	}
	return m.Reasoning
}

type chatMessage struct {
	Role string `json:"role"`
	// Content is null beside tool calls when there is no text, as the wire
	// documents it: some hosts reject an empty string there.
	Content *string `json:"content"`

	ToolCalls  []chatToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`

	ProviderSpecificFields *providerFields `json:"provider_specific_fields,omitempty"`
}

type chatTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters,omitempty"`
	} `json:"function"`
}

// chatToolCall is a call, or in a stream a piece of one.
type chatToolCall struct {
	Index    int    `json:"index,omitempty"` // streams only
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// toolCallBuilder puts streamed calls together. The id and name come with a
// call's first piece; later pieces carry only its index.
type toolCallBuilder struct {
	calls []ToolCall
	at    map[int]int // the wire's index to the position in calls
}

func (b *toolCallBuilder) add(d chatToolCall) int {
	i, open := b.at[d.Index]
	// A second id under a known index is another call: a host that numbers
	// every call 0 would otherwise run two scripts together.
	if !open || (d.ID != "" && b.calls[i].ID != "" && d.ID != b.calls[i].ID) {
		if b.at == nil {
			b.at = map[int]int{}
		}
		i = len(b.calls)
		b.at[d.Index] = i
		b.calls = append(b.calls, ToolCall{})
	}
	c := &b.calls[i]
	if c.ID == "" {
		c.ID = d.ID
	}
	if c.Name == "" {
		c.Name = d.Function.Name
	}
	c.Arguments += d.Function.Arguments
	return i
}

type chatResponse struct {
	Choices []struct {
		Message      replyMessage `json:"message"`
		FinishReason string       `json:"finish_reason"`
	} `json:"choices"`
	Usage *usage `json:"usage"`
}

func (r *chatResponse) fill(out *CompletionResponse) {
	if len(r.Choices) > 0 {
		out.Content = r.Choices[0].Message.Content
		out.Reasoning = r.Choices[0].Message.thinking()
		out.FinishReason = r.Choices[0].FinishReason
		for _, tc := range r.Choices[0].Message.ToolCalls {
			out.ToolCalls = append(out.ToolCalls, ToolCall{ID: tc.ID, Name: tc.Function.Name, Arguments: tc.Function.Arguments})
		}
		if f := r.Choices[0].Message.ProviderSpecificFields; f != nil {
			out.ThoughtSignatures = f.ThoughtSignatures
		}
	}
	if r.Usage != nil {
		r.Usage.fill(out)
	}
}

type usage struct {
	PromptTokens            int `json:"prompt_tokens"`
	CompletionTokens        int `json:"completion_tokens"`
	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (u *usage) fill(out *CompletionResponse) {
	out.InputTokens = u.PromptTokens
	out.OutputTokens = u.CompletionTokens
	if u.CompletionTokensDetails != nil {
		out.ReasoningTokens = u.CompletionTokensDetails.ReasoningTokens
	}
	if u.PromptTokensDetails != nil {
		out.CachedTokens = u.PromptTokensDetails.CachedTokens
	}
}

// StreamError is an error the upstream reported inside a stream that had
// already started with HTTP 200 — the way several gateways refuse a request
// for quota or billing. It is returned rather than read as an empty turn so
// the message (often the only thing that says what to fix) reaches the user.
type StreamError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    any    `json:"code"`
}

func (e *StreamError) Error() string {
	if code := fmt.Sprint(e.Code); e.Code != nil && code != "" {
		return fmt.Sprintf("upstream error (%s): %s", code, e.Message)
	}
	return "upstream error: " + e.Message
}

type apiError struct {
	StatusCode int
	Body       string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("llm: status %d: %s", e.StatusCode, e.Body)
}

func buildMessages(in []Message) []chatMessage {
	out := make([]chatMessage, 0, len(in))
	for _, m := range in {
		msg := chatMessage{Role: roleFor(m.Role), Content: &m.Content, ToolCallID: m.ToolCallID}
		for _, tc := range m.ToolCalls {
			w := chatToolCall{ID: tc.ID, Type: "function"}
			w.Function.Name, w.Function.Arguments = tc.Name, tc.Arguments
			msg.ToolCalls = append(msg.ToolCalls, w)
		}
		if len(msg.ToolCalls) > 0 && m.Content == "" {
			msg.Content = nil
		}
		// Only an assistant message carries signatures back; the field
		// is omitted otherwise, so hosts that do not know it never see it.
		if msg.Role == "assistant" && len(m.ThoughtSignatures) > 0 {
			msg.ProviderSpecificFields = &providerFields{ThoughtSignatures: m.ThoughtSignatures}
		}
		out = append(out, msg)
	}
	return out
}

func buildTools(in []Tool) []chatTool {
	var out []chatTool
	for _, t := range in {
		w := chatTool{Type: "function"}
		w.Function.Name, w.Function.Description, w.Function.Parameters = t.Name, t.Description, t.Parameters
		out = append(out, w)
	}
	return out
}

// roleFor maps llm's roles to OpenAI vocabulary. Unknown roles
// fall through to "user" — the upstream rejects bogus values with a
// clear error, so over-validating here gains nothing.
func roleFor(r string) string {
	switch r {
	case "system", "assistant", "tool":
		return r
	default:
		return "user"
	}
}

func (c *openAIClient) postChat(ctx context.Context, wire chatRequest) (*chatResponse, error) {
	body, err := json.Marshal(wire)
	if err != nil {
		return nil, fmt.Errorf("llm: marshal: %w", err)
	}
	respBody, err := c.doJSONPost(ctx, "/chat/completions", body)
	if err != nil {
		return nil, err
	}
	defer func() { _ = respBody.Close() }()
	var parsed chatResponse
	if err := json.NewDecoder(respBody).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("llm: decode: %w", err)
	}
	return &parsed, nil
}

// doJSONPost issues the request and returns the still-unread response
// body on success. Transport errors, 429s, and 5xx are retried with
// exponential backoff plus jitter, honouring a Retry-After header when
// the upstream sends one; every other status fails immediately, since
// the server will reject the identical request the same way next time.
//
// Nothing is read from a successful body here, and a failed attempt's
// body is drained and closed before the next one — so the streaming
// caller downstream always receives a fresh, fully-unconsumed stream.
func (c *openAIClient) doJSONPost(ctx context.Context, path string, body []byte) (io.ReadCloser, error) {
	var lastErr error
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(body))
		if err != nil {
			// A malformed base URL fails identically on every attempt.
			return nil, fmt.Errorf("llm: request: %w", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		bearer := c.apiKey
		if c.tokenSource != nil {
			// A token that cannot be fetched fails the call: retrying the
			// completion would only ask the same token source again.
			if bearer, err = c.tokenSource.Token(ctx); err != nil {
				return nil, fmt.Errorf("llm: token: %w", err)
			}
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		for k, v := range c.headers {
			req.Header.Set(k, v)
		}

		hint := absentRetryAfter()
		resp, err := c.http.Do(req)
		switch {
		case err != nil:
			lastErr = fmt.Errorf("llm: do: %w", err)
		case resp.StatusCode >= 200 && resp.StatusCode < 300:
			return resp.Body, nil
		default:
			buf, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			hint = parseRetryAfterHeader(resp.Header.Get("Retry-After"), time.Now())
			lastErr = &apiError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(buf))}
			if !isRetryableStatus(resp.StatusCode) {
				return nil, lastErr
			}
		}

		// A cancelled Run isn't a provider failure — report it as
		// itself rather than as whatever the in-flight attempt returned.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if attempt >= c.maxRetries {
			return nil, lastErr
		}
		if err := sleepCtx(ctx, retryDelay(c.retryBaseDelay, attempt, hint)); err != nil {
			return nil, err
		}
	}
}

var _ Client = (*openAIClient)(nil)
