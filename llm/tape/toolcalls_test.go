package tape

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/llm"
)

type answering struct{ resp llm.CompletionResponse }

func (a answering) Name() string { return "answering" }
func (a answering) Complete(context.Context, llm.CompletionRequest) (llm.CompletionResponse, error) {
	return a.resp, nil
}
func (a answering) Stream(context.Context, llm.CompletionRequest, func(string)) (llm.CompletionResponse, error) {
	return a.resp, nil
}

func toolRequest(args, result string) llm.CompletionRequest {
	return llm.CompletionRequest{
		Model: "m",
		Tools: []llm.Tool{{Name: "javascript", Description: "Run it.", Parameters: json.RawMessage(`{"type":"object"}`)}},
		Messages: []llm.Message{
			{Role: "user", Content: "go"},
			{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "s1", Name: "javascript", Arguments: args}}},
			{Role: "tool", ToolCallID: "s1", Content: result},
		},
	}
}

// The hash was taken before requests knew tools (commit 8f5e37f). If it
// moves, every tape recorded so far stops matching.
func TestHashOfARequestWithoutToolsHasNotMoved(t *testing.T) {
	temp := 0.5
	got := Hash(llm.CompletionRequest{Model: "m", Temperature: &temp, Messages: []llm.Message{
		{Role: "system", Content: "s"}, {Role: "user", Content: "u"},
		{Role: "assistant", Content: "a", ThoughtSignatures: []string{"x"}},
	}})
	if want := "0028000390efdfc08a27386794214c357d88fa6182ad40b6ec8373b41e5c3a05"; got != want {
		t.Errorf("hash = %s, want %s", got, want)
	}
}

func TestToolCallsReplay(t *testing.T) {
	want := llm.CompletionResponse{ToolCalls: []llm.ToolCall{{ID: "p1", Name: "javascript", Arguments: `{"code":"answer(2)"}`}}, FinishReason: "tool_calls"}
	var tapeFile bytes.Buffer
	req := toolRequest(`{"code":"log(1)"}`, "1")
	if _, err := NewRecorder(answering{want}, &tapeFile, nil).Stream(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	raw := tapeFile.String()

	load := func() *Player {
		p, err := Load(strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	got, err := load().Stream(context.Background(), req, nil)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("replayed %+v, %v; want %+v", got, err, want)
	}

	// Each part of a native call is something the model saw, so a change in
	// any of them is another request, and the error says which.
	for name, c := range map[string]struct {
		change func(*llm.CompletionRequest)
		detail string
	}{
		"arguments": {func(r *llm.CompletionRequest) { r.Messages[1].ToolCalls[0].Arguments = `{"code":"log(2)"}` },
			`message 1 (assistant), tool call 0 differs at byte 13: "{\"code\":\"log(2)\"}", recorded "{\"code\":\"log(1)\"}"`},
		"call id": {func(r *llm.CompletionRequest) { r.Messages[1].ToolCalls[0].ID = "s2" }, `message 1 (assistant) has other tool calls`},
		"no call": {func(r *llm.CompletionRequest) { r.Messages[1].ToolCalls = nil }, `message 1 (assistant) has other tool calls`},
		"answers": {func(r *llm.CompletionRequest) { r.Messages[2].ToolCallID = "s2" }, `message 2 (tool) answers call "s2", recorded "s1"`},
		"tools":   {func(r *llm.CompletionRequest) { r.Tools[0].Description = "Run." }, `the tools offered differ`},
	} {
		for _, normalize := range []func(string) string{nil, Volatile} {
			r := toolRequest(`{"code":"log(1)"}`, "1")
			c.change(&r)
			p := load()
			p.Normalize = normalize
			_, err := p.Stream(context.Background(), r, nil)
			if want := "tape: request does not match recorded call 1: " + c.detail; err == nil || err.Error() != want {
				t.Errorf("%s (normalize %v): %v\nwant %s", name, normalize != nil, err, want)
			}
		}
	}
}

func TestNormalizeReachesToolArguments(t *testing.T) {
	var tapeFile bytes.Buffer
	_, _ = NewRecorder(answering{}, &tapeFile, nil).Complete(context.Background(), toolRequest(`{"code":"// took 0.31s"}`, "ok 0.31s"))
	p, err := Load(&tapeFile)
	if err != nil {
		t.Fatal(err)
	}
	p.Normalize = Volatile
	if _, err := p.Complete(context.Background(), toolRequest(`{"code":"// took 0.52s"}`, "ok 0.52s")); err != nil {
		t.Error(err)
	}
}

// Arguments are JSON inside a string. A secret with a quote or a newline in
// it is spelled differently there, and a redactor that only sees that
// spelling would let it onto the tape.
func TestRedactionReachesInsideToolArguments(t *testing.T) {
	const secret = "pa\"ss\nword"
	redact := func(s string) string { return strings.ReplaceAll(s, secret, "[redacted]") }
	args, _ := json.Marshal(map[string]any{"code": "login('" + secret + "')", "opts": []any{secret, 1}})
	req := toolRequest(string(args), "ok")
	var tapeFile bytes.Buffer
	resp := llm.CompletionResponse{ToolCalls: []llm.ToolCall{{ID: "p", Name: "javascript", Arguments: string(args)}}}
	got, err := NewRecorder(answering{resp}, &tapeFile, redact).Complete(context.Background(), req)
	if err != nil || got.ToolCalls[0].Arguments != string(args) || req.Messages[1].ToolCalls[0].Arguments != string(args) {
		t.Fatalf("recording changed the live call: %+v, %v", got, err)
	}
	var e Entry
	if err := json.Unmarshal(tapeFile.Bytes(), &e); err != nil {
		t.Fatal(err)
	}
	want := `{"code":"login('[redacted]')","opts":["[redacted]",1]}`
	if a, b := e.Request.Messages[1].ToolCalls[0].Arguments, e.Response.ToolCalls[0].Arguments; a != want || b != want {
		t.Errorf("on tape: %s and %s, want %s", a, b, want)
	}
	// The hash is taken before redaction, so it still replays.
	p, _ := Load(&tapeFile)
	if _, err := p.Complete(context.Background(), req); err != nil {
		t.Error(err)
	}
}

// Writing a tape compacts the schema and escapes "<", so the recorded bytes
// are not the live ones although nothing changed.
func TestNormalizeAcceptsASchemaTheTapeSpelledDifferently(t *testing.T) {
	req := func(result string) llm.CompletionRequest {
		r := toolRequest(`{}`, result)
		r.Tools[0].Parameters = json.RawMessage("{\n  \"type\": \"object\", \"description\": \"a < b\"\n}")
		return r
	}
	var tapeFile bytes.Buffer
	_, _ = NewRecorder(answering{}, &tapeFile, nil).Complete(context.Background(), req("0.31s"))
	p, err := Load(&tapeFile)
	if err != nil {
		t.Fatal(err)
	}
	p.Normalize = Volatile
	if _, err := p.Complete(context.Background(), req("0.52s")); err != nil {
		t.Error(err)
	}
}
