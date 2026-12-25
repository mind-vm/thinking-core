package api_test

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

func TestConnectionsOverHTTP(t *testing.T) {
	var signedIn atomic.Bool
	e := newEnvWith(t, func(o *workflow.Options) {
		o.Effects = map[string]workflow.Effect{"notify": {
			Class: sandbox.Irreversible, Prompt: "declare function notify(to: string): void;",
			Deliver: func(context.Context, workflow.Delivery) error {
				if signedIn.Load() {
					return nil
				}
				return workflow.NeedsConnection("mail/ada", errors.New("expired"))
			},
		}}
	}, true, 0, fakellm.Script(`notify("bob@x"); answer("sent")`))
	tok := e.tokenA
	e.call(tok, "PUT", "/v1/definitions/d", map[string]any{"model": "m", "packs": []string{"notify"}, "allow_irreversible": []string{"notify"}}, nil)
	e.start(tok, "d", "go")
	type needs struct {
		Connections []struct {
			Connection string
			Effects    int
		}
	}
	var l needs
	for end := time.Now().Add(wait); len(l.Connections) != 1; time.Sleep(20 * time.Millisecond) {
		if e.call(tok, "GET", "/v1/connections", nil, &l); time.Now().After(end) {
			t.Fatal("nothing needs a connection")
		}
	}
	if c := l.Connections[0]; c.Connection != "mail/ada" || c.Effects != 1 {
		t.Fatalf("needed = %+v", c)
	}
	var other needs
	if e.call(e.tokenB, "GET", "/v1/connections", nil, &other); len(other.Connections) != 0 {
		t.Error("tenant B sees tenant A's connection")
	}
	signedIn.Store(true)
	body := map[string]string{"connection": "mail/ada"}
	if c := e.call(e.principal("sam", "sales"), "POST", "/v1/connections/ready", body, nil); c != http.StatusForbidden {
		t.Errorf("a principal = %d, want 403", c)
	}
	if c := e.call(tok, "POST", "/v1/connections/ready", map[string]string{}, nil); c != http.StatusBadRequest {
		t.Errorf("no name = %d, want 400", c)
	}
	var got struct{ Woken int }
	if e.call(e.tokenB, "POST", "/v1/connections/ready", body, &got); got.Woken != 0 {
		t.Error("tenant B woke tenant A's delivery")
	}
	if c := e.call(tok, "POST", "/v1/connections/ready", body, &got); c != http.StatusOK || got.Woken != 1 {
		t.Errorf("ready = %d, woken %d", c, got.Woken)
	}
}
