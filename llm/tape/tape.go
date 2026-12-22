// Package tape records the calls an llm.Client answers and plays them back.
//
// A Recorder wraps a live client and writes one JSON line per call: the
// request, the response or error, tokens and duration. A Player is an
// llm.Client that answers from such a file. A recorded run against a real
// model then turns into a test of everything around the model (the loop, the
// reply adapters, the sandbox), with no key, no cost and no variance, and a
// run that went wrong can be stepped through again exactly.
//
// A tape only replays the run it recorded. When the prompt changes, the
// recorded answers no longer belong to it, and the Player says so with a
// *MismatchError instead of answering a question it was never asked.
package tape

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mind-vm/thinking-core/llm"
)

// Entry is one line of a tape. The JSON names are the file format, kept
// apart from llm's Go structs so that a field added there does not silently
// change what old tapes mean.
type Entry struct {
	Seq        int       `json:"seq"`
	Time       time.Time `json:"time"`
	Method     string    `json:"method"` // "complete" or "stream"
	Hash       string    `json:"hash"`
	Request    Request   `json:"request"`
	Response   *Response `json:"response,omitempty"`
	Error      *Error    `json:"error,omitempty"`
	DurationMS int64     `json:"duration_ms"`
}

// Request is the recorded form of llm.CompletionRequest.
type Request struct {
	Model       string    `json:"model,omitempty"`
	Temperature *float64  `json:"temperature,omitempty"`
	MaxTokens   *int      `json:"max_tokens,omitempty"`
	Messages    []Message `json:"messages"`
	Tools       []Tool    `json:"tools,omitempty"`
}

// Tool is the recorded form of llm.Tool.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// ToolCall is the recorded form of llm.ToolCall.
type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Message is the recorded form of llm.Message.
type Message struct {
	Role              string   `json:"role"`
	Content           string   `json:"content"`
	ThoughtSignatures []string `json:"thought_signatures,omitempty"`

	// Omitted when empty, like Request.Tools: the hash is taken over this
	// JSON, and a field that always appeared would orphan every older tape.
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

// Response is the recorded form of llm.CompletionResponse.
type Response struct {
	Content           string   `json:"content"`
	Model             string   `json:"model,omitempty"`
	InputTokens       int      `json:"input_tokens"`
	OutputTokens      int      `json:"output_tokens"`
	CachedTokens      int      `json:"cached_tokens,omitempty"`
	ReasoningTokens   int      `json:"reasoning_tokens,omitempty"`
	Reasoning         string   `json:"reasoning,omitempty"`
	FinishReason      string   `json:"finish_reason,omitempty"`
	ThoughtSignatures []string `json:"thought_signatures,omitempty"`

	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
}

// Error is a recorded failure. Upstream is set when the provider sent an
// error frame, so a replay hands the loop the same *llm.StreamError and the
// code path that met it is the one under test.
type Error struct {
	Message  string           `json:"message"`
	Upstream *llm.StreamError `json:"upstream,omitempty"`
}

func requestOf(req llm.CompletionRequest) Request {
	msgs := make([]Message, len(req.Messages))
	for i, m := range req.Messages {
		msgs[i] = Message{Role: m.Role, Content: m.Content, ThoughtSignatures: m.ThoughtSignatures, ToolCalls: callsOf(m.ToolCalls), ToolCallID: m.ToolCallID}
	}
	out := Request{Model: req.Model, Temperature: req.Temperature, MaxTokens: req.MaxTokens, Messages: msgs}
	for _, t := range req.Tools {
		out.Tools = append(out.Tools, Tool(t))
	}
	return out
}

func callsOf(in []llm.ToolCall) []ToolCall {
	var out []ToolCall
	for _, c := range in {
		out = append(out, ToolCall(c))
	}
	return out
}

func responseOf(r llm.CompletionResponse) *Response {
	return &Response{
		Content: r.Content, Model: r.Model,
		InputTokens: r.InputTokens, OutputTokens: r.OutputTokens,
		CachedTokens: r.CachedTokens, ReasoningTokens: r.ReasoningTokens,
		Reasoning: r.Reasoning, FinishReason: r.FinishReason,
		ThoughtSignatures: r.ThoughtSignatures,
		ToolCalls:         callsOf(r.ToolCalls),
	}
}

func (r *Response) completion() llm.CompletionResponse {
	out := llm.CompletionResponse{
		Content: r.Content, Model: r.Model,
		InputTokens: r.InputTokens, OutputTokens: r.OutputTokens,
		CachedTokens: r.CachedTokens, ReasoningTokens: r.ReasoningTokens,
		Reasoning: r.Reasoning, FinishReason: r.FinishReason,
		ThoughtSignatures: r.ThoughtSignatures,
	}
	for _, c := range r.ToolCalls {
		out.ToolCalls = append(out.ToolCalls, llm.ToolCall(c))
	}
	return out
}

func (e *Error) err() error {
	if e.Upstream != nil {
		u := *e.Upstream
		return &u
	}
	return errors.New(e.Message)
}

// Hash identifies a request by everything the model sees. It is taken
// before redaction, so a tape whose text was redacted on the way to disk
// still matches the live request a replay is asked.
func Hash(req llm.CompletionRequest) string {
	b, _ := json.Marshal(requestOf(req)) // plain strings and numbers: cannot fail
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Recorder is an llm.Client that passes every call to Inner and writes it
// to the tape.
type Recorder struct {
	inner  llm.Client
	redact func(string) string

	mu  sync.Mutex
	w   io.Writer
	seq int
	err error
}

// NewRecorder records the calls inner answers to w. redact, when non-nil,
// is applied to every text written (prompts, replies, reasoning): a prompt
// carries whatever the workspace and the user put into it, and a tape is a
// file people pass around. Nil writes the text as sent.
func NewRecorder(inner llm.Client, w io.Writer, redact func(string) string) *Recorder {
	return &Recorder{inner: inner, w: w, redact: redact}
}

// Name is the wrapped client's, so whatever reports the provider still
// reports the real one.
func (r *Recorder) Name() string { return r.inner.Name() }

// Err is the first error writing the tape met. A failed write does not
// fail the call: the model answered and the run should go on, but a caller
// that needs the tape (an eval) checks Err at the end and discards the run.
func (r *Recorder) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

func (r *Recorder) Complete(ctx context.Context, req llm.CompletionRequest) (llm.CompletionResponse, error) {
	start := time.Now()
	resp, err := r.inner.Complete(ctx, req)
	r.write(ctx, "complete", req, resp, err, start)
	return resp, err
}

func (r *Recorder) Stream(ctx context.Context, req llm.CompletionRequest, onChunk func(string)) (llm.CompletionResponse, error) {
	start := time.Now()
	resp, err := r.inner.Stream(ctx, req, onChunk)
	r.write(ctx, "stream", req, resp, err, start)
	return resp, err
}

func (r *Recorder) write(ctx context.Context, method string, req llm.CompletionRequest, resp llm.CompletionResponse, err error, start time.Time) {
	// A call cut off by its own context is the caller giving up, not the
	// model answering; replaying it would teach the next run a timeout
	// that belongs to this one.
	if err != nil && ctx.Err() != nil {
		return
	}
	e := Entry{
		Time: start.UTC(), Method: method, Hash: Hash(req),
		Request: requestOf(req), DurationMS: time.Since(start).Milliseconds(),
	}
	if err != nil {
		e.Error = &Error{Message: err.Error()}
		var se *llm.StreamError
		if errors.As(err, &se) {
			u := *se
			e.Error.Upstream = &u
		}
	} else {
		e.Response = responseOf(resp)
	}
	r.redactEntry(&e)

	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	e.Seq = r.seq
	b, merr := json.Marshal(e)
	if merr == nil {
		_, merr = r.w.Write(append(b, '\n'))
	}
	if merr != nil && r.err == nil {
		r.err = merr
	}
}

func (r *Recorder) redactEntry(e *Entry) {
	if r.redact == nil {
		return
	}
	for i := range e.Request.Messages {
		e.Request.Messages[i].Content = r.redact(e.Request.Messages[i].Content)
		redactCalls(e.Request.Messages[i].ToolCalls, r.redact)
	}
	if e.Response != nil {
		e.Response.Content = r.redact(e.Response.Content)
		e.Response.Reasoning = r.redact(e.Response.Reasoning)
		redactCalls(e.Response.ToolCalls, r.redact)
	}
	if e.Error != nil {
		e.Error.Message = r.redact(e.Error.Message)
		if e.Error.Upstream != nil {
			e.Error.Upstream.Message = r.redact(e.Error.Upstream.Message)
		}
	}
}

// redactCalls redacts arguments as the values they hold: in the JSON text a
// secret with a quote or a newline is spelled with escapes and would not be
// recognised. Text that is not JSON is redacted as it stands. Arguments with
// nothing to redact keep the bytes the model wrote.
func redactCalls(calls []ToolCall, redact func(string) string) {
	for i := range calls {
		var v any
		dec := json.NewDecoder(strings.NewReader(calls[i].Arguments))
		dec.UseNumber()
		if err := dec.Decode(&v); err != nil || dec.More() {
			calls[i].Arguments = redact(calls[i].Arguments)
			continue
		}
		changed := false
		v = redactValue(v, redact, &changed)
		if !changed {
			continue
		}
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(v) // it was just decoded from JSON: cannot fail
		calls[i].Arguments = strings.TrimSuffix(b.String(), "\n")
	}
}

func redactValue(v any, redact func(string) string, changed *bool) any {
	switch t := v.(type) {
	case string:
		r := redact(t)
		*changed = *changed || r != t
		return r
	case []any:
		for i := range t {
			t[i] = redactValue(t[i], redact, changed)
		}
	case map[string]any:
		for k := range t {
			t[k] = redactValue(t[k], redact, changed)
		}
	}
	return v
}

// ErrExhausted is returned when a Player is asked more often than its tape
// was: the run being replayed went further than the one recorded.
var ErrExhausted = errors.New("tape: every recorded call has been played")

// MismatchError is returned when a Player is asked a request its tape does
// not hold. Seq names the recorded call it was compared to (the first one
// not yet played) and Detail where the two part.
type MismatchError struct {
	Seq    int
	Detail string
}

func (e *MismatchError) Error() string {
	return fmt.Sprintf("tape: request does not match recorded call %d: %s", e.Seq, e.Detail)
}

// Player is an llm.Client that answers from a tape.
//
// A request is answered by the first unplayed entry with the same Hash, not
// strictly by position: the sandbox's ai() and the loop share one client,
// and calls a script makes concurrently reach it in no fixed order.
type Player struct {
	// Lenient answers a request no entry matches with the next unplayed
	// entry instead of a *MismatchError. It is for following a recorded
	// run after a prompt change, to see what the change does to it; the
	// answers then belong to a slightly different question, so a test
	// should not use it.
	Lenient bool

	// Normalize, when set, is the second test a request gets when its Hash
	// matches no entry: the live and the recorded request are compared
	// after Normalize has rewritten every message. Tool output a script
	// logs carries what changes from run to run (go test's timings, a
	// timestamp), and without this one such line makes every later turn
	// of a real coding run a mismatch. Volatile is the usual choice. It
	// compares the text the tape holds, so a redacted part never matches
	// this way.
	Normalize func(string) string

	mu      sync.Mutex
	entries []Entry
	played  []bool
}

// Load reads a tape.
func Load(r io.Reader) (*Player, error) {
	p := &Player{}
	dec := json.NewDecoder(bufio.NewReader(r))
	for {
		var e Entry
		if err := dec.Decode(&e); err == io.EOF {
			break
		} else if err != nil {
			return nil, fmt.Errorf("tape: entry %d: %w", len(p.entries)+1, err)
		}
		p.entries = append(p.entries, e)
	}
	p.played = make([]bool, len(p.entries))
	return p, nil
}

// Open reads the tape at path.
func Open(path string) (*Player, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return Load(f)
}

// Name says the answers come from a tape, so a log of a replayed run is
// never mistaken for a call that reached a provider.
func (p *Player) Name() string { return "tape" }

// OffersTools reports whether any recorded request offered the model native
// tools. A host that can prompt with or without them has to ask the same way
// again, or no request matches. Any, not the first: calls made by ai() share
// the tape and never offer tools.
func (p *Player) OffersTools() bool {
	for _, e := range p.entries {
		if len(e.Request.Tools) > 0 {
			return true
		}
	}
	return false
}

// Remaining is how many recorded calls have not been played. A replay test
// asserts zero at the end: a run that stopped early is a changed run too.
func (p *Player) Remaining() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, done := range p.played {
		if !done {
			n++
		}
	}
	return n
}

func (p *Player) Complete(ctx context.Context, req llm.CompletionRequest) (llm.CompletionResponse, error) {
	return p.play(ctx, req, nil, false)
}

// Stream delivers the recorded reply as one chunk: the tape keeps what the
// model said, not how the network cut it up.
func (p *Player) Stream(ctx context.Context, req llm.CompletionRequest, onChunk func(string)) (llm.CompletionResponse, error) {
	return p.play(ctx, req, onChunk, true)
}

func (p *Player) play(ctx context.Context, req llm.CompletionRequest, onChunk func(string), streamed bool) (llm.CompletionResponse, error) {
	if err := ctx.Err(); err != nil {
		return llm.CompletionResponse{}, err
	}
	e, err := p.take(req)
	if err != nil {
		return llm.CompletionResponse{}, err
	}
	if e.Error != nil {
		return llm.CompletionResponse{}, e.Error.err()
	}
	if e.Response == nil {
		return llm.CompletionResponse{}, fmt.Errorf("tape: recorded call %d has neither a response nor an error", e.Seq)
	}
	resp := e.Response.completion()
	if onChunk != nil && resp.Content != "" {
		onChunk(resp.Content)
	}
	if req.OnToolCall != nil && streamed {
		for i, c := range resp.ToolCalls {
			req.OnToolCall(llm.ToolCallDelta{Index: i, Name: c.Name, Arguments: c.Arguments})
		}
	}
	return resp, nil
}

func (p *Player) take(req llm.CompletionRequest) (Entry, error) {
	h := Hash(req)
	p.mu.Lock()
	defer p.mu.Unlock()
	next := -1
	for i, e := range p.entries {
		if p.played[i] {
			continue
		}
		if next < 0 {
			next = i
		}
		if e.Hash == h || p.sameNormalized(e.Request, req) {
			p.played[i] = true
			return e, nil
		}
	}
	if next < 0 {
		return Entry{}, ErrExhausted
	}
	if p.Lenient {
		p.played[next] = true
		return p.entries[next], nil
	}
	rec, live := p.entries[next].Request, requestOf(req)
	if p.Normalize != nil {
		// The raw first difference is often one Normalize already forgave
		// (a timing); the one that made the match fail comes later.
		rec, live = normalized(rec, p.Normalize), normalized(live, p.Normalize)
	}
	return Entry{}, &MismatchError{Seq: p.entries[next].Seq, Detail: diff(rec, live)}
}

func (p *Player) sameNormalized(rec Request, live llm.CompletionRequest) bool {
	if p.Normalize == nil || rec.Model != live.Model || len(rec.Messages) != len(live.Messages) {
		return false
	}
	now := requestOf(live)
	if !sameTools(rec.Tools, now.Tools) {
		return false
	}
	for i, m := range rec.Messages {
		l := now.Messages[i]
		if m.Role != l.Role || m.ToolCallID != l.ToolCallID || p.Normalize(m.Content) != p.Normalize(l.Content) ||
			!slices.Equal(normalizedCalls(m.ToolCalls, p.Normalize), normalizedCalls(l.ToolCalls, p.Normalize)) {
			return false
		}
	}
	return true
}

// sameTools compares the definitions as a tape would write them: marshalling
// compacts a schema and escapes "<", so recorded bytes differ from live ones
// that mean the same.
func sameTools(a, b []Tool) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

func normalizedCalls(in []ToolCall, f func(string) string) []ToolCall {
	out := slices.Clone(in)
	for i := range out {
		out[i].Arguments = f(out[i].Arguments)
	}
	return out
}

func normalized(r Request, f func(string) string) Request {
	msgs := make([]Message, len(r.Messages))
	for i, m := range r.Messages {
		m.Content = f(m.Content)
		m.ToolCalls = normalizedCalls(m.ToolCalls, f)
		msgs[i] = m
	}
	r.Messages = msgs
	return r
}

// volatileRe matches what differs between two runs of the same commands:
// RFC 3339 timestamps, clock times, Go durations ("0.312s", "1m2.5s",
// "850ms"), go test's "(cached)" in place of a duration (a replay rebuilds
// the same workspace, so its test results come from the cache), and the
// modification time ls -l prints ("Dec 22 08:41", or a year), and what a Go
// panic's stack trace numbers afresh on every run: goroutine ids, pointer
// arguments and frame offsets. A short hex constant (0xff) is code and stays.
var volatileRe = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?` +
	`|\b(?:Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec) +\d{1,2} +(?:\d{2}:\d{2}|\d{4})\b` +
	`|\b\d{2}:\d{2}:\d{2}(?:\.\d+)?\b` +
	`|\b(?:\d+h)?(?:\d+m)?\d+(?:\.\d+)?(?:ns|µs|us|ms|s)\b` +
	`|\(cached\)` +
	`|\bgoroutine \d+\b|\+0x[0-9a-f]+\b|\b0x[0-9a-f]{6,}\b`)

// Volatile masks timestamps, durations and go test's "(cached)", for
// Player.Normalize.
func Volatile(s string) string { return volatileRe.ReplaceAllString(s, "<t>") }

// diff names the first place a live request parts from a recorded one, so
// a failed replay says which turn changed instead of only that one did.
func diff(rec, live Request) string {
	if rec.Model != live.Model {
		return fmt.Sprintf("model %q, recorded %q", live.Model, rec.Model)
	}
	if !sameTools(rec.Tools, live.Tools) {
		return "the tools offered differ"
	}
	for i := 0; i < len(rec.Messages) && i < len(live.Messages); i++ {
		r, l := rec.Messages[i], live.Messages[i]
		if r.Role != l.Role {
			return fmt.Sprintf("message %d is %s, recorded %s", i, l.Role, r.Role)
		}
		if r.Content != l.Content {
			return fmt.Sprintf("message %d (%s) differs at byte %d: %q, recorded %q", i, l.Role, firstDiff(r.Content, l.Content), around(l.Content, firstDiff(r.Content, l.Content)), around(r.Content, firstDiff(r.Content, l.Content)))
		}
		if r.ToolCallID != l.ToolCallID {
			return fmt.Sprintf("message %d (%s) answers call %q, recorded %q", i, l.Role, l.ToolCallID, r.ToolCallID)
		}
		if len(r.ToolCalls) != len(l.ToolCalls) {
			return fmt.Sprintf("message %d (%s) has other tool calls", i, l.Role)
		}
		for j, rc := range r.ToolCalls {
			lc := l.ToolCalls[j]
			if rc.ID != lc.ID || rc.Name != lc.Name {
				return fmt.Sprintf("message %d (%s) has other tool calls", i, l.Role)
			}
			if at := firstDiff(rc.Arguments, lc.Arguments); rc.Arguments != lc.Arguments {
				return fmt.Sprintf("message %d (%s), tool call %d differs at byte %d: %q, recorded %q", i, l.Role, j, at, around(lc.Arguments, at), around(rc.Arguments, at))
			}
		}
	}
	if len(rec.Messages) != len(live.Messages) {
		return fmt.Sprintf("%d messages, recorded %d", len(live.Messages), len(rec.Messages))
	}
	// Same text everywhere: a redacted tape can only show this, or the
	// sampling settings moved.
	return "sampling settings, thought signatures, or text the tape holds redacted"
}

func firstDiff(a, b string) int {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	return i
}

func around(s string, at int) string {
	lo, hi := max(at-20, 0), min(at+40, len(s))
	return s[lo:hi]
}
