package api_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

func TestUnclearEffectFlow(t *testing.T) {
	e := newEnvWith(t, func(o *workflow.Options) {
		o.Effects = map[string]workflow.Effect{"notify": {
			Class: sandbox.Irreversible, Prompt: "declare function notify(to: string): void;", Unrepeatable: true,
			Deliver: func(context.Context, workflow.Delivery) error { return errors.New("no answer") },
		}}
	}, true, 0, fakellm.Script(`notify("bob@x"); answer("sent")`))
	tok := e.tokenA
	if code := e.call(tok, "PUT", "/v1/definitions/d", map[string]any{"model": "m", "packs": []string{"notify"}, "allow_irreversible": []string{"notify"}}, nil); code >= 300 {
		t.Fatalf("define = %d", code)
	}
	ag := e.start(tok, "d", "go")
	// The script got its receipt and is done; the delivery is another matter.
	e.waitStatus(tok, ag.ID, "completed")

	type effect struct {
		ID, Status, Name, Decision string
		AgentID                    string `json:"agent_id"`
		DecidedBy                  string `json:"decided_by"`
	}
	var list struct{ Effects []effect }
	for end := time.Now().Add(wait); len(list.Effects) != 1; time.Sleep(20 * time.Millisecond) {
		if e.call(tok, "GET", "/v1/effects?status=unclear", nil, &list); time.Now().After(end) {
			t.Fatalf("no unclear delivery: %+v", list)
		}
	}
	ef := list.Effects[0]
	if ef.AgentID != ag.ID || ef.Name != "notify" {
		t.Fatalf("effect = %+v", ef)
	}
	for _, tc := range []struct {
		token, method, path string
		body                any
		want                int
	}{
		{tok, "GET", "/v1/effects?status=lost", nil, 400},
		{e.tokenB, "POST", "/v1/effects/" + ef.ID, map[string]string{"outcome": "performed"}, 404},
		{tok, "POST", "/v1/effects/" + ef.ID, map[string]string{"outcome": "maybe"}, 400},
		{tok, "POST", "/v1/effects/nope", map[string]string{"outcome": "performed"}, 404},
		{tok, "POST", "/v1/effects/" + ef.ID, map[string]string{"outcome": "performed", "reason": "it arrived"}, 200},
		{tok, "POST", "/v1/effects/" + ef.ID, map[string]string{"outcome": "retry"}, 409},
	} {
		if code := e.call(tc.token, tc.method, tc.path, tc.body, nil, "X-Actor", "ada"); code != tc.want {
			t.Errorf("%s %s %v = %d, want %d", tc.method, tc.path, tc.body, code, tc.want)
		}
	}
	var other struct{ Effects []effect }
	if e.call(e.tokenB, "GET", "/v1/effects", nil, &other); len(other.Effects) != 0 {
		t.Errorf("tenant B sees %d deliveries", len(other.Effects))
	}
	if e.call(tok, "GET", "/v1/effects", nil, &list); len(list.Effects) != 1 || list.Effects[0].Status != "delivered" || list.Effects[0].DecidedBy != "tenant:ada" {
		t.Errorf("after the decision: %+v", list.Effects)
	}
}
