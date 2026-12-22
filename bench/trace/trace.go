// Package trace keeps what a benchmark run said and was told, in full, and
// renders it for a person to read.
//
// A score says that a run failed and an answer says how it ended; neither
// says why. The why is a turn somewhere in the middle: a page that was never
// fetched, a prompt line read another way than it was meant. So a bench keeps
// every request and reply of every run, and writes each failed one out as
// Markdown.
package trace

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Message is one message of a request.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Call is one model call: everything sent and everything that came back.
type Call struct {
	Messages  []Message     `json:"messages"`
	Tools     string        `json:"tools,omitempty"` // the request's tool definitions, as JSON
	Reasoning string        `json:"reasoning,omitempty"`
	Reply     string        `json:"reply"`
	Finish    string        `json:"finish_reason,omitempty"`
	In        int           `json:"prompt_tokens"`
	Out       int           `json:"completion_tokens"`
	Took      time.Duration `json:"took_ns"`
	Error     string        `json:"error,omitempty"`
}

// --- recording --------------------------------------------------------

// Recorder collects one run's calls. It is safe for concurrent use.
type Recorder struct {
	mu    sync.Mutex
	calls []Call
}

// Calls is what was recorded so far.
func (r *Recorder) Calls() []Call {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Call(nil), r.calls...)
}

type recorderKey struct{}

// With returns a context whose requests through a Transport go to r.
func With(ctx context.Context, r *Recorder) context.Context {
	return context.WithValue(ctx, recorderKey{}, r)
}

// Transport records chat completions at the wire, where every agent looks
// the same whichever client it brought, and where a retry is seen as the
// extra request it is. Which run a request belongs to comes from its context.
// Headers are never recorded: that is where the key is.
type Transport struct{ Base http.RoundTripper }

// RoundTrip implements http.RoundTripper.
func (t Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}
	rec, _ := req.Context().Value(recorderKey{}).(*Recorder)
	if rec == nil || req.Body == nil {
		return base.RoundTrip(req)
	}
	body, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return nil, err
	}
	out := req.Clone(req.Context())
	out.Body = io.NopCloser(bytes.NewReader(body))
	c := requestCall(body)
	start := time.Now()
	resp, err := base.RoundTrip(out)
	if err != nil {
		c.Error, c.Took = err.Error(), time.Since(start)
		rec.add(c)
		return nil, err
	}
	resp.Body = &tee{ReadCloser: resp.Body, done: func(b []byte) {
		c.Took = time.Since(start)
		readReply(&c, resp.StatusCode, b)
		rec.add(c)
	}}
	return resp, nil
}

func (r *Recorder) add(c Call) {
	r.mu.Lock()
	r.calls = append(r.calls, c)
	r.mu.Unlock()
}

// tee hands over the body when it ends or is closed, whichever is first, so
// a stream is passed on as it arrives and a reply cut short is still kept.
type tee struct {
	io.ReadCloser
	buf  bytes.Buffer
	once sync.Once
	done func([]byte)
}

func (t *tee) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	t.buf.Write(p[:n])
	if err != nil {
		t.once.Do(func() { t.done(t.buf.Bytes()) })
	}
	return n, err
}

func (t *tee) Close() error {
	t.once.Do(func() { t.done(t.buf.Bytes()) })
	return t.ReadCloser.Close()
}

type wireCall struct {
	Index    int `json:"index"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type wireMessage struct {
	Role             string          `json:"role"`
	Content          json.RawMessage `json:"content"`
	Reasoning        string          `json:"reasoning"`
	ReasoningContent string          `json:"reasoning_content"`
	ToolCalls        []wireCall      `json:"tool_calls"`
}

func requestCall(body []byte) Call {
	var in struct {
		Messages []wireMessage   `json:"messages"`
		Tools    json.RawMessage `json:"tools"`
	}
	_ = json.Unmarshal(body, &in)
	c := Call{Tools: string(in.Tools)}
	for _, m := range in.Messages {
		c.Messages = append(c.Messages, Message{Role: m.Role, Content: text(m.Content) + renderCalls(m.ToolCalls)})
	}
	return c
}

func text(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// renderCalls shows a tool call with its arguments decoded: a script inside
// a JSON string, with every newline as \n, is what nobody can read.
func renderCalls(calls []wireCall) string {
	var b strings.Builder
	for _, tc := range calls {
		fmt.Fprintf(&b, "\n[tool call: %s]\n", tc.Function.Name)
		var args map[string]any
		if json.Unmarshal([]byte(tc.Function.Arguments), &args) != nil {
			b.WriteString(tc.Function.Arguments)
			continue
		}
		keys := make([]string, 0, len(args))
		for k := range args {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			v, ok := args[k].(string)
			if !ok {
				j, _ := json.Marshal(args[k])
				v = string(j)
			}
			if strings.Contains(v, "\n") {
				v = "\n" + v
			}
			fmt.Fprintf(&b, "%s: %s\n", k, v)
		}
	}
	return b.String()
}

// readReply fills c from a whole-body or a streamed reply.
func readReply(c *Call, status int, body []byte) {
	type chunk struct {
		Choices []struct {
			Message wireMessage `json:"message"`
			Delta   wireMessage `json:"delta"`
			Finish  string      `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			In  int `json:"prompt_tokens"`
			Out int `json:"completion_tokens"`
		} `json:"usage"`
		Error json.RawMessage `json:"error"`
	}
	if status >= 300 {
		c.Error = fmt.Sprintf("HTTP %d: %s", status, body)
		return
	}
	var calls []wireCall
	known := false
	take := func(ch chunk) {
		known = true
		if len(ch.Error) > 0 && string(ch.Error) != "null" {
			c.Error = string(ch.Error)
		}
		if ch.Usage != nil {
			c.In, c.Out = ch.Usage.In, ch.Usage.Out
		}
		if len(ch.Choices) == 0 {
			return
		}
		if f := ch.Choices[0].Finish; f != "" {
			c.Finish = f
		}
		for _, m := range []wireMessage{ch.Choices[0].Message, ch.Choices[0].Delta} {
			if t := text(m.Content); t != "null" {
				c.Reply += t
			}
			// Some hosts send the same thinking under both names.
			if m.ReasoningContent != "" {
				c.Reasoning += m.ReasoningContent
			} else {
				c.Reasoning += m.Reasoning
			}
			for _, tc := range m.ToolCalls {
				if n := len(calls); n > 0 && calls[n-1].Index == tc.Index && tc.Function.Name == "" {
					calls[n-1].Function.Arguments += tc.Function.Arguments
				} else {
					calls = append(calls, tc)
				}
			}
		}
	}
	if whole := bytes.TrimSpace(body); len(whole) > 0 && whole[0] == '{' {
		var ch chunk
		if json.Unmarshal(whole, &ch) == nil {
			take(ch)
		}
	} else {
		sc := bufio.NewScanner(bytes.NewReader(body))
		sc.Buffer(nil, len(body)+1)
		for sc.Scan() {
			data, ok := strings.CutPrefix(sc.Text(), "data:")
			var ch chunk
			if ok && json.Unmarshal([]byte(data), &ch) == nil {
				take(ch)
			}
		}
	}
	if !known {
		c.Error = "unreadable reply: " + string(body)
	}
	c.Reply += renderCalls(calls)
}

// --- writing ------------------------------------------------------------

// WriteJSONL writes one call per line.
func WriteJSONL(w io.Writer, calls []Call) error {
	enc := json.NewEncoder(w)
	for _, c := range calls {
		if err := enc.Encode(c); err != nil {
			return err
		}
	}
	return nil
}

// Field is one line of a trace's head.
type Field struct{ Name, Value string }

// WriteMarkdown writes a run as one readable document. Nothing is shortened.
// Each call shows only the messages the one before did not have, so a long
// run reads once, top to bottom; where the harness rewrote what the model had
// already been sent (an elided script, a compaction), it says so and shows
// the messages again, because that is something the model saw too.
func WriteMarkdown(w io.Writer, title string, head []Field, calls []Call) error {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", title)
	for _, f := range head {
		if strings.Contains(f.Value, "\n") {
			fmt.Fprintf(&b, "\n**%s:**\n\n%s\n", f.Name, block(f.Value))
		} else if f.Value != "" {
			fmt.Fprintf(&b, "- **%s:** %s\n", f.Name, f.Value)
		}
	}
	var prev []Message
	tools := ""
	for i, c := range calls {
		fmt.Fprintf(&b, "\n## Call %d\n\n%d prompt tokens, %d completion tokens, %.1f s", i+1, c.In, c.Out, c.Took.Seconds())
		if c.Finish != "" {
			fmt.Fprintf(&b, ", finish: %s", c.Finish)
		}
		b.WriteString("\n")
		if c.Tools != tools {
			fmt.Fprintf(&b, "\n### Tools\n\n%s", block(c.Tools))
			tools = c.Tools
		}
		same := 0
		for same < len(prev) && same < len(c.Messages) && prev[same] == c.Messages[same] {
			same++
		}
		if same < len(prev) {
			fmt.Fprintf(&b, "\n> The harness rewrote the history from message %d on; shown again as sent.\n", same+1)
		}
		for n, m := range c.Messages[same:] {
			fmt.Fprintf(&b, "\n### Sent, message %d: %s\n\n%s", same+n+1, m.Role, block(m.Content))
		}
		prev = c.Messages
		if c.Reasoning != "" {
			fmt.Fprintf(&b, "\n### Model thought\n\n%s", block(c.Reasoning))
		}
		if c.Error != "" {
			fmt.Fprintf(&b, "\n### Error\n\n%s", block(c.Error))
		} else {
			fmt.Fprintf(&b, "\n### Model replied\n\n%s", block(c.Reply))
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// block fences s with more backticks than s holds in a row, because replies
// are full of fences themselves.
func block(s string) string {
	longest, run := 2, 0
	for _, r := range s {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	f := strings.Repeat("`", longest+1)
	return f + "text\n" + strings.TrimRight(s, "\n") + "\n" + f + "\n"
}
