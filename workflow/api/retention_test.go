package api_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

func TestEraseAndRetentionOverHTTP(t *testing.T) {
	block := make(chan struct{})
	e := newEnvWith(t, func(o *workflow.Options) {
		o.Effects = map[string]workflow.Effect{"notify": {
			Class: sandbox.Irreversible, Prompt: "declare function notify(to: string): void;",
			Deliver: func(ctx context.Context, _ workflow.Delivery) error {
				select {
				case <-block:
				case <-ctx.Done():
				}
				return ctx.Err()
			},
		}}
	}, true, 0, fakellm.Script(`notify("bob@x"); answer("sent")`))
	tok := e.tokenA
	e.call(tok, "PUT", "/v1/definitions/d", map[string]any{"model": "m", "packs": []string{"notify"}, "allow_irreversible": []string{"notify"}}, nil)
	ag := e.start(tok, "d", "go")
	e.waitStatus(tok, ag.ID, "completed")
	path := "/v1/agents/" + ag.ID

	var open struct {
		Effects []struct{ ID, Name, Status string }
	}
	if c := e.call(tok, "POST", path+"/erase", nil, &open); c != http.StatusConflict || len(open.Effects) != 1 || open.Effects[0].Name != "notify" {
		t.Fatalf("with an open delivery = %d %+v", c, open)
	}
	close(block)
	eventuallyCode(t, func() int { return e.call(tok, "POST", path+"/erase", nil, nil) }, http.StatusOK)
	if c := e.call(tok, "GET", path+"/steps", nil, nil); c != http.StatusGone {
		t.Errorf("steps = %d, want 410", c)
	}
	var got struct {
		ErasedAt *string `json:"erased_at"`
	}
	if e.call(tok, "GET", path, nil, &got); got.ErasedAt == nil {
		t.Error("the agent does not say that it was erased")
	}

	sam := e.principal("sam", "sales")
	for _, tc := range []struct {
		token string
		body  map[string]any
		want  int
	}{
		{sam, map[string]any{"days": 30, "dry_run": false}, 403},
		{tok, map[string]any{"days": 30}, 400}, // erasing is never what a left out field means
		{tok, map[string]any{"dry_run": false}, 400},
		{tok, map[string]any{"definition": "nope", "days": 30, "dry_run": false}, 404},
		{tok, map[string]any{"definition": "d", "days": 30, "dry_run": true}, 200},
		{tok, map[string]any{"days": 90, "dry_run": false}, 200},
	} {
		if c := e.call(tc.token, "PUT", "/v1/retention", tc.body, nil); c != tc.want {
			t.Errorf("%v = %d, want %d", tc.body, c, tc.want)
		}
	}
	if c := e.call(sam, "POST", path+"/erase", nil, nil); c != http.StatusForbidden {
		t.Errorf("a principal erases = %d", c)
	}
	var list struct {
		Retention []struct {
			Definition string
			Days       int
		}
	}
	if e.call(tok, "GET", "/v1/retention", nil, &list); len(list.Retention) != 1 || list.Retention[0].Days != 90 {
		t.Errorf("settings = %+v, want only the one that was no dry run", list.Retention)
	}
}

func eventuallyCode(t *testing.T, call func() int, want int) {
	t.Helper()
	got := 0
	for end := time.Now().Add(wait); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if got = call(); got == want {
			return
		}
	}
	t.Fatalf("= %d, want %d", got, want)
}
