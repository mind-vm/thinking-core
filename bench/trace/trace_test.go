package trace

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The recorder has to read both shapes a provider answers in, keep a failed
// request, and never keep the key.
func TestTransportRecordsWholeStreamedAndFailedReplies(t *testing.T) {
	replies := []struct {
		status int
		body   string
	}{
		{200, `{"choices":[{"message":{"content":null,"reasoning_content":"hm","tool_calls":[{"index":0,"function":{"name":"javascript","arguments":"{\"code\":\"log(1)\\nlog(2)\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":7,"completion_tokens":3}}`},
		{200, "data: {\"choices\":[{\"delta\":{\"content\":\"he\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"llo\"},\"finish_reason\":\"stop\"}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":9,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"},
		{429, `slow down`},
	}
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(replies[n].status)
		_, _ = io.WriteString(w, replies[n].body)
		n++
	}))
	defer srv.Close()
	rec := &Recorder{}
	ctx := With(context.Background(), rec)
	client := &http.Client{Transport: Transport{}}
	for i, r := range replies {
		req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL, strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer sk-secret")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if string(got) != r.body {
			t.Errorf("reply %d reached the client changed: %q", i, got)
		}
	}
	calls := rec.Calls()
	if len(calls) != 3 {
		t.Fatalf("recorded %d calls, want 3", len(calls))
	}
	if c := calls[0]; c.Reply != "\n[tool call: javascript]\ncode: \nlog(1)\nlog(2)\n" || c.Reasoning != "hm" || c.In != 7 || c.Out != 3 {
		t.Errorf("whole reply: %+v", c)
	}
	if c := calls[1]; c.Reply != "hello" || c.Finish != "stop" || c.In != 9 {
		t.Errorf("streamed reply: %+v", c)
	}
	if c := calls[2]; c.Error != "HTTP 429: slow down" {
		t.Errorf("failed request: %+v", c)
	}
	var b bytes.Buffer
	_ = WriteJSONL(&b, calls)
	if strings.Contains(b.String(), "sk-secret") {
		t.Error("the key is in the trace")
	}
}

func TestMarkdownShowsEachMessageOnceAndSaysWhenHistoryChanged(t *testing.T) {
	calls := []Call{
		{Messages: []Message{{"system", "rules"}, {"user", "task"}}, Reply: "```js\nlog(1)\n```", In: 10, Out: 2},
		{Messages: []Message{{"system", "rules"}, {"user", "task"}, {"assistant", "```js\nlog(1)\n```"}, {"user", "1"}}, Reply: "ok"},
		{Messages: []Message{{"system", "rules"}, {"user", "task"}, {"assistant", "(elided)"}, {"user", "1"}}, Reply: "done"},
	}
	var b bytes.Buffer
	if err := WriteMarkdown(&b, "t", []Field{{"Got", "7"}}, calls); err != nil {
		t.Fatal(err)
	}
	s := b.String()
	for want, n := range map[string]int{
		"- **Got:** 7\n": 1, "rules\n": 1, "task\n": 1, "(elided)\n": 1,
		"> The harness rewrote the history from message 3 on; shown again as sent.\n": 1,
		"````text\n```js\nlog(1)\n```\n````\n":                                        2,
	} {
		if got := strings.Count(s, want); got != n {
			t.Errorf("%q appears %d times, want %d in\n%s", want, got, n, s)
		}
	}
}
