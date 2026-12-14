package api_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

type sentView struct {
	ID             int64          `json:"id"`
	InstanceID     string         `json:"instance_id"`
	Name           string         `json:"name"`
	Payload        map[string]any `json:"payload"`
	Source         string         `json:"source"`
	SentBy         string         `json:"sent_by"`
	IdempotencyKey string         `json:"idempotency_key"`
	ConsumedAt     *string        `json:"consumed_at"`
	Delivered      bool           `json:"delivered"`
	Duplicate      bool           `json:"duplicate"`
	Error          string         `json:"error"`
}

// signalEnv publishes a workflow that waits for "paid" and then for "shipped",
// and starts one instance of it under the key "INV-1".
func signalEnv(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t, true, 0)
	var put map[string]any
	if code := e.call(e.tokenA, "PUT", "/v1/definitions/order", map[string]any{
		"kind": "workflow", "code": `const p = signal("paid"); return {paid: p};`}, &put); code != http.StatusCreated {
		t.Fatalf("PUT = %d %v", code, put)
	}
	var a struct {
		ID             string `json:"id"`
		CorrelationKey string `json:"correlation_key"`
	}
	if code := e.call(e.tokenA, "POST", "/v1/agents", map[string]any{"definition": "order", "input": map[string]any{}, "key": "INV-1"}, &a); code != http.StatusCreated || a.CorrelationKey != "INV-1" {
		t.Fatalf("POST agent = %d %+v", code, a)
	}
	got := e.waitStatus(e.tokenA, a.ID, "waiting")
	if got.WaitingReason != "signal" {
		t.Fatalf("waiting_reason = %q, want signal", got.WaitingReason)
	}
	return e, a.ID
}

func TestSignalOverHTTP(t *testing.T) {
	e, id := signalEnv(t)
	tok := e.tokenA

	// The key shows on the agent as read back.
	var ag struct {
		CorrelationKey string `json:"correlation_key"`
	}
	e.call(tok, "GET", "/v1/agents/"+id, nil, &ag)
	if ag.CorrelationKey != "INV-1" {
		t.Errorf("GET agent correlation_key = %q", ag.CorrelationKey)
	}

	// Refusals first: none of them may touch the waiting instance.
	instPath := "/v1/workflows/instances/" + id + "/signals"
	for _, tc := range []struct {
		what, path string
		body       any
		want       int
	}{
		{"undeclared name", instPath, map[string]any{"name": "nope"}, 422},
		{"bad name", instPath, map[string]any{"name": "has space"}, 422},
		{"payload not an object", instPath, `{"name":"paid","payload":[1]}`, 422},
		{"payload over the cap", instPath, map[string]any{"name": "paid", "payload": map[string]any{"x": strings.Repeat("a", 70<<10)}}, 413},
		{"body over the cap", instPath, `{"name":"paid","payload":{"x":"` + strings.Repeat("x", 400<<10) + `"}}`, 413},
		{"unknown field", instPath, `{"name":"paid","nmae":"x"}`, 400},
		{"not JSON", instPath, `{`, 400},
		{"empty body", instPath, nil, 400},
		{"key on the instance route", instPath, map[string]any{"name": "paid", "key": "INV-1"}, 400},
		{"not a uuid", "/v1/workflows/instances/nope/signals", map[string]any{"name": "paid"}, 404},
		{"unknown instance", "/v1/workflows/instances/00000000-0000-0000-0000-000000000000/signals", map[string]any{"name": "paid"}, 404},
		{"no key", "/v1/workflows/order/signals", map[string]any{"name": "paid"}, 400},
		{"no live holder of the key", "/v1/workflows/order/signals", map[string]any{"key": "INV-2", "name": "paid"}, 404},
		{"unknown definition", "/v1/workflows/nobody/signals", map[string]any{"key": "INV-1", "name": "paid"}, 404},
	} {
		var out sentView
		if code := e.call(tok, "POST", tc.path, tc.body, &out); code != tc.want {
			t.Errorf("%s: %d %+v, want %d", tc.what, code, out, tc.want)
		} else if out.Error == "" {
			t.Errorf("%s: no error text", tc.what)
		}
	}
	if code := e.call(tok, "POST", instPath, nil, nil); code != 400 {
		t.Errorf("empty body = %d", code)
	}
	e.waitStatus(tok, id, "waiting")

	// By key, with an idempotency key: delivered, and the instance completes.
	var sent sentView
	body := map[string]any{"key": "INV-1", "name": "paid", "payload": map[string]any{"amount": 7}, "idempotency_key": "k-1"}
	if code := e.call(tok, "POST", "/v1/workflows/order/signals", body, &sent); code != http.StatusAccepted {
		t.Fatalf("send by key = %d %+v", code, sent)
	}
	if !sent.Delivered || sent.Duplicate || sent.InstanceID != id || sent.Name != "paid" || sent.Source != "api" ||
		sent.SentBy != "tenant" || sent.IdempotencyKey != "k-1" || sent.Payload["amount"] != float64(7) || sent.ID == 0 {
		t.Fatalf("sent = %+v", sent)
	}
	done := e.waitStatus(tok, id, "completed")
	_ = done

	// The retry after the instance has ended still answers, as a duplicate.
	var again sentView
	if code := e.call(tok, "POST", "/v1/workflows/order/signals", body, &again); code != http.StatusAccepted {
		t.Fatalf("retry = %d %+v", code, again)
	}
	if !again.Duplicate || again.ID != sent.ID || !again.Delivered {
		t.Errorf("retry = %+v, want the same signal as a duplicate", again)
	}
	// The same key for another message is a conflict.
	body["payload"] = map[string]any{"amount": 8}
	if code := e.call(tok, "POST", "/v1/workflows/order/signals", body, &again); code != http.StatusConflict {
		t.Errorf("same key, other payload = %d, want 409", code)
	}

	// An ended instance takes nothing more: 409 by id, 404 by key (the key
	// belongs to no live instance).
	if code := e.call(tok, "POST", instPath, map[string]any{"name": "paid"}, nil); code != http.StatusConflict {
		t.Errorf("signal to an ended instance = %d, want 409", code)
	}
	if code := e.call(tok, "POST", "/v1/workflows/order/signals", map[string]any{"key": "INV-1", "name": "paid"}, nil); code != http.StatusNotFound {
		t.Errorf("signal by the key of an ended instance = %d, want 404", code)
	}

	// The list: oldest first, with what became of each.
	var list struct {
		Signals []sentView `json:"signals"`
	}
	if code := e.call(tok, "GET", instPath, nil, &list); code != 200 || len(list.Signals) != 1 {
		t.Fatalf("GET signals = %d %+v", code, list)
	}
	if s := list.Signals[0]; s.Name != "paid" || s.ConsumedAt == nil || s.IdempotencyKey != "k-1" || s.Payload["amount"] != float64(7) {
		t.Errorf("listed = %+v", s)
	}
}

func TestSignalBufferedWhenNotWaiting(t *testing.T) {
	e := newEnv(t, false, 0)
	e.call(e.tokenA, "PUT", "/v1/definitions/order", map[string]any{"kind": "workflow", "code": `return signal("paid");`}, nil)
	var a struct{ ID string }
	e.call(e.tokenA, "POST", "/v1/agents", map[string]any{"definition": "order", "input": map[string]any{}}, &a)
	// No worker has run the instance, so it is not at signal(): the send is
	// kept for it.
	var sent sentView
	if code := e.call(e.tokenA, "POST", "/v1/workflows/instances/"+a.ID+"/signals", map[string]any{"name": "paid"}, &sent); code != 202 {
		t.Fatalf("send = %d %+v", code, sent)
	}
	if sent.Delivered || sent.Duplicate || sent.ConsumedAt != nil || len(sent.Payload) != 0 {
		t.Errorf("buffered = %+v", sent)
	}
}

func TestSignalTenantIsolationAndRole(t *testing.T) {
	e, id := signalEnv(t)
	body := map[string]any{"name": "paid"}
	instPath := "/v1/workflows/instances/" + id + "/signals"

	// Another tenant: the instance, and the key, are not there.
	if code := e.call(e.tokenB, "POST", instPath, body, nil); code != 404 {
		t.Errorf("other tenant by id = %d, want 404", code)
	}
	if code := e.call(e.tokenB, "POST", "/v1/workflows/order/signals", map[string]any{"key": "INV-1", "name": "paid"}, nil); code != 404 {
		t.Errorf("other tenant by key = %d, want 404", code)
	}
	if code := e.call(e.tokenB, "GET", instPath, nil, nil); code != 404 {
		t.Errorf("other tenant list = %d, want 404", code)
	}
	if code := e.call("", "POST", instPath, body, nil); code != 401 {
		t.Errorf("no token = %d, want 401", code)
	}

	// Roles.
	plain := e.principal("pat", "approver")
	sig := e.principal("sam", "signaler")
	for _, path := range []string{instPath, "/v1/workflows/order/signals"} {
		b := map[string]any{"name": "paid", "key": "INV-1"}
		if path == instPath {
			b = body
		}
		if code := e.call(plain, "POST", path, b, nil); code != 403 {
			t.Errorf("principal without the role, %s = %d, want 403", path, code)
		}
	}
	if code := e.call(plain, "GET", instPath, nil, nil); code != 200 {
		t.Errorf("reading the list needs no role: %d", code)
	}
	var sent sentView
	if code := e.call(sig, "POST", instPath, body, &sent); code != 202 || sent.SentBy != "sam" || !sent.Delivered {
		t.Errorf("signaler = %d %+v", code, sent)
	}
}

// An instance with more signals than one page is read to its end by the
// cursor, in order, with no signal twice.
func TestSignalsPastTheFirstThousand(t *testing.T) {
	e, id := signalEnv(t)
	const total = 1205
	if _, err := e.pool.Exec(t.Context(),
		`INSERT INTO signals (tenant_id, agent_id, name, payload, payload_hash, source, sent_by)
		 SELECT $1, $2, 'n' || g, '{}', '\x00', 'api', 'x' FROM generate_series(1, $3) g`, e.tenA.ID, id, total); err != nil {
		t.Fatal(err)
	}
	var seen []int64
	after := int64(0)
	for pages := 0; pages < 20; pages++ {
		var page struct {
			Signals []struct {
				ID int64 `json:"id"`
			} `json:"signals"`
		}
		if code := e.call(e.tokenA, "GET", fmt.Sprintf("/v1/workflows/instances/%s/signals?after=%d&limit=500", id, after), nil, &page); code != 200 {
			t.Fatalf("page = %d", code)
		}
		if len(page.Signals) == 0 {
			break
		}
		for _, s := range page.Signals {
			seen = append(seen, s.ID)
		}
		after = seen[len(seen)-1]
	}
	if len(seen) != total {
		t.Fatalf("read %d signals, want %d", len(seen), total)
	}
	for i := 1; i < len(seen); i++ {
		if seen[i] <= seen[i-1] {
			t.Fatalf("signal %d (id %d) does not follow id %d", i, seen[i], seen[i-1])
		}
	}
	var junk map[string]any
	for _, q := range []string{"after=x", "limit=-1", "after=-3"} {
		if code := e.call(e.tokenA, "GET", "/v1/workflows/instances/"+id+"/signals?"+q, nil, &junk); code != http.StatusBadRequest {
			t.Errorf("?%s = %d, want 400", q, code)
		}
	}
}
