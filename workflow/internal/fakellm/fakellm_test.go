package fakellm_test

import (
	"context"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

func TestRepliesInOrderThenFails(t *testing.T) {
	srv := fakellm.New(t, "first", fakellm.Script(`answer("x")`))
	c, err := llm.NewOpenAI(llm.Config{APIKey: "k", BaseURL: srv.URL, MaxRetries: -1})
	if err != nil {
		t.Fatal(err)
	}
	ask := func(q string) (string, error) {
		r, err := c.Stream(context.Background(), llm.CompletionRequest{
			Messages: []llm.Message{{Role: "user", Content: q}},
		}, func(string) {})
		return r.Content, err
	}

	if got, err := ask("one"); err != nil || got != "first" {
		t.Fatalf("first reply = %q, %v", got, err)
	}
	if got, err := ask("two"); err != nil || !strings.Contains(got, "```javascript") {
		t.Fatalf("second reply = %q, %v", got, err)
	}
	if _, err := ask("three"); err == nil {
		t.Fatal("a request past the script succeeded; it must fail")
	}

	reqs := srv.Requests()
	if len(reqs) != 3 {
		t.Fatalf("recorded %d requests, want 3", len(reqs))
	}
	if !strings.Contains(string(reqs[0]), "one") || !strings.Contains(string(reqs[1]), "two") {
		t.Fatalf("request bodies not recorded in order: %s | %s", reqs[0], reqs[1])
	}
}
