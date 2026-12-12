package api_test

import (
	"net/http"
	"strings"
	"testing"
)

type webhookView struct {
	ID     string   `json:"id"`
	URL    string   `json:"url"`
	Events []string `json:"events"`
	Secret string   `json:"secret"`
}

func TestWebhooks_AdminOnlyAndSecretShownOnce(t *testing.T) {
	e := newEnv(t, false, 0)
	principal := e.principal("pat", "approver")

	var created webhookView
	if code := e.call(e.tokenA, "POST", "/v1/webhooks", map[string]any{"url": "https://example.com/hook", "events": []string{"approval"}}, &created); code != http.StatusCreated {
		t.Fatalf("create = %d", code)
	}
	if !strings.HasPrefix(created.Secret, "whsec_") || created.ID == "" {
		t.Fatalf("created = %+v", created)
	}

	var raw map[string]any
	if code := e.call(e.tokenA, "GET", "/v1/webhooks", nil, &raw); code != http.StatusOK {
		t.Fatalf("list = %d", code)
	}
	list, _ := raw["webhooks"].([]any)
	if len(list) != 1 {
		t.Fatalf("list = %v", raw)
	}
	if _, has := list[0].(map[string]any)["secret"]; has {
		t.Fatalf("the listing carries the secret: %v", list[0])
	}

	for _, c := range []struct{ method, path string }{
		{"POST", "/v1/webhooks"}, {"GET", "/v1/webhooks"}, {"DELETE", "/v1/webhooks/" + created.ID},
	} {
		if code := e.call(principal, c.method, c.path, map[string]any{"url": "https://example.com/x"}, nil); code != http.StatusForbidden {
			t.Errorf("principal %s %s = %d, want 403", c.method, c.path, code)
		}
	}

	if code := e.call(e.tokenB, "DELETE", "/v1/webhooks/"+created.ID, nil, nil); code != http.StatusNotFound {
		t.Fatalf("another tenant's delete = %d, want 404", code)
	}
	if code := e.call(e.tokenA, "DELETE", "/v1/webhooks/"+created.ID, nil, nil); code != http.StatusNoContent {
		t.Fatalf("delete = %d, want 204", code)
	}
	if code := e.call(e.tokenA, "GET", "/v1/webhooks", nil, &raw); code != http.StatusOK || len(raw["webhooks"].([]any)) != 0 {
		t.Fatalf("list after delete = %d %v", code, raw)
	}
}

func TestWebhooks_BadInputIs400(t *testing.T) {
	e := newEnv(t, false, 0)
	for name, body := range map[string]map[string]any{
		"no url":        {},
		"plain http":    {"url": "http://example.com/hook"},
		"loopback":      {"url": "https://127.0.0.1/hook"},
		"metadata":      {"url": "https://169.254.169.254/"},
		"unknown event": {"url": "https://example.com/hook", "events": []string{"step"}},
	} {
		var out map[string]string
		if code := e.call(e.tokenA, "POST", "/v1/webhooks", body, &out); code != http.StatusBadRequest || out["error"] == "" {
			t.Errorf("%s: %d %v, want 400 with a message", name, code, out)
		}
	}
}
