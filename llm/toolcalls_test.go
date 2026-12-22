package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// toolServer answers every request with body and keeps what was sent.
func toolServer(t *testing.T, contentType, body string) (Client, *[]string) {
	t.Helper()
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		sent = append(sent, string(b))
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return testClient(t, srv, -1), &sent
}

var jsTool = Tool{Name: "javascript", Description: "Run it.", Parameters: json.RawMessage(`{"type":"object","properties":{"code":{"type":"string"}},"required":["code"]}`)}

// The frames GLM-5.3 Flash streamed on Melious (2026-12-22), two calls in
// one reply: the id and name come once, then as null.
func TestStreamAssemblesToolCallsFromDeltas(t *testing.T) {
	frames := []string{
		`{"choices":[{"delta":{"content":"Two calls."}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"id":"call_a","function":{"arguments":"","name":"javascript"},"type":"function","index":0}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"id":null,"function":{"arguments":"{\"code\": \"log(","name":null},"type":"function","index":0}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"id":null,"function":{"arguments":"1)\"}","name":null},"type":"function","index":0}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"id":"call_b","function":{"arguments":"{\"code\": \"log(2)\"}","name":"javascript"},"type":"function","index":1}]},"finish_reason":"tool_calls"}]}`,
	}
	c, _ := toolServer(t, "text/event-stream", "data: "+strings.Join(frames, "\n\ndata: ")+"\n\ndata: [DONE]\n\n")
	var chunks string
	var deltas []ToolCallDelta
	got, err := c.Stream(context.Background(), CompletionRequest{
		Messages: []Message{{Role: "user", Content: "hi"}}, Tools: []Tool{jsTool},
		OnToolCall: func(d ToolCallDelta) { deltas = append(deltas, d) },
	}, func(s string) { chunks += s })
	if err != nil {
		t.Fatal(err)
	}
	want := []ToolCall{
		{ID: "call_a", Name: "javascript", Arguments: `{"code": "log(1)"}`},
		{ID: "call_b", Name: "javascript", Arguments: `{"code": "log(2)"}`},
	}
	if !reflect.DeepEqual(got.ToolCalls, want) {
		t.Errorf("tool calls = %+v, want %+v", got.ToolCalls, want)
	}
	wantDeltas := []ToolCallDelta{
		{Index: 0, Name: "javascript", Arguments: `{"code": "log(`},
		{Index: 0, Name: "javascript", Arguments: `1)"}`},
		{Index: 1, Name: "javascript", Arguments: `{"code": "log(2)"}`},
	}
	if !reflect.DeepEqual(deltas, wantDeltas) {
		t.Errorf("deltas = %+v, want %+v", deltas, wantDeltas)
	}
	// Arguments are not text: a caller that prints chunks must not show them.
	if got.Content != "Two calls." || chunks != "Two calls." || got.FinishReason != "tool_calls" {
		t.Errorf("content %q, chunks %q, finish %q", got.Content, chunks, got.FinishReason)
	}
}

// A host that numbers every call 0 but gives each its own id sends two
// calls, not one with both arguments run together.
func TestStreamSplitsCallsThatShareAnIndex(t *testing.T) {
	c, _ := toolServer(t, "text/event-stream",
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"javascript","arguments":"{\"code\":\"1\"}"}}]}}]}`+"\n\n"+
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"b","function":{"name":"javascript","arguments":"{\"code\":\"2\"}"}}]}}]}`+"\n\n")
	got, err := c.Stream(context.Background(), CompletionRequest{Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []ToolCall{{ID: "a", Name: "javascript", Arguments: `{"code":"1"}`}, {ID: "b", Name: "javascript", Arguments: `{"code":"2"}`}}
	if !reflect.DeepEqual(got.ToolCalls, want) {
		t.Errorf("tool calls = %+v, want %+v", got.ToolCalls, want)
	}
}

func TestCompleteSendsAndReadsToolCalls(t *testing.T) {
	c, sent := toolServer(t, "application/json",
		`{"choices":[{"message":{"content":null,"tool_calls":[{"id":"x","type":"function","function":{"name":"javascript","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)
	got, err := c.Complete(context.Background(), CompletionRequest{
		Model: "m", Tools: []Tool{jsTool},
		Messages: []Message{
			{Role: "user", Content: "hi"},
			{Role: "assistant", ToolCalls: []ToolCall{{ID: "s1", Name: "javascript", Arguments: `{"code":"log(1)"}`}}},
			{Role: "tool", ToolCallID: "s1", Content: "1"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []ToolCall{{ID: "x", Name: "javascript", Arguments: "{}"}}; got.Content != "" || !reflect.DeepEqual(got.ToolCalls, want) {
		t.Errorf("reply = %q %+v, want %+v", got.Content, got.ToolCalls, want)
	}
	want := `{"model":"m","messages":[{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"s1","type":"function","function":{"name":"javascript","arguments":"{\"code\":\"log(1)\"}"}}]},` +
		`{"role":"tool","content":"1","tool_call_id":"s1"}],` +
		`"tools":[{"type":"function","function":{"name":"javascript","description":"Run it.","parameters":{"type":"object","properties":{"code":{"type":"string"}},"required":["code"]}}}]}`
	if (*sent)[0] != want {
		t.Errorf("sent\n%s\nwant\n%s", (*sent)[0], want)
	}
}

// Without tools the request is byte for byte what it was before they
// existed: a host that does not know the fields never sees them.
func TestARequestWithoutToolsIsUnchanged(t *testing.T) {
	c, sent := toolServer(t, "application/json", `{"choices":[{"message":{"content":"ok"}}]}`)
	if _, err := c.Complete(context.Background(), CompletionRequest{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}, {Role: "assistant"}, {Role: "odd", Content: "x"}}}); err != nil {
		t.Fatal(err)
	}
	if want := `{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":""},{"role":"user","content":"x"}]}`; (*sent)[0] != want {
		t.Errorf("sent %s, want %s", (*sent)[0], want)
	}
}

// A streaming request a host rejects falls back to Complete, and the tools
// have to come along: the retry is what a host's "failed to parse tool call
// arguments" (HTTP 400) gets.
func TestStreamFallbackKeepsTools(t *testing.T) {
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		if len(bodies) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"tool_calls":[{"id":"x","function":{"name":"javascript","arguments":"{}"}}]}}]}`)
	}))
	defer srv.Close()
	got, err := testClient(t, srv, -1).Stream(context.Background(), CompletionRequest{Messages: []Message{{Role: "user", Content: "hi"}}, Tools: []Tool{jsTool}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.ToolCalls) != 1 || len(bodies) != 2 || !strings.Contains(bodies[1], `"tools":[`) {
		t.Errorf("calls %+v after requests %q", got.ToolCalls, bodies)
	}
}
