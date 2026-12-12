package workflow

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/redact"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

// receiver is a webhook endpoint that records what it was sent. It runs on
// 127.0.0.1, which the default client refuses on purpose, so every test that
// delivers injects http.DefaultClient through Options.WebhookClient.
type receiver struct {
	srv *httptest.Server
	mu  sync.Mutex
	got []received
	// status answers the nth request (1-based); nil means 200.
	status func(n int) int
}

type received struct {
	id, sig string
	body    []byte
}

func newReceiver(t *testing.T) *receiver {
	t.Helper()
	rc := &receiver{}
	rc.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rc.mu.Lock()
		rc.got = append(rc.got, received{id: r.Header.Get("Webhook-Id"), sig: r.Header.Get("Webhook-Signature"), body: b})
		n := len(rc.got)
		rc.mu.Unlock()
		code := http.StatusOK
		if rc.status != nil {
			code = rc.status(n)
		}
		w.WriteHeader(code)
	}))
	t.Cleanup(rc.srv.Close)
	return rc
}

func (rc *receiver) requests() []received {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return append([]received(nil), rc.got...)
}

func withClient(o *Options) { o.WebhookClient = http.DefaultClient }

// verify recomputes the signature the way a receiver is told to.
func verify(t *testing.T, secret string, r received) {
	t.Helper()
	var ts, v1 string
	for _, part := range strings.Split(r.sig, ",") {
		k, v, _ := strings.Cut(part, "=")
		switch k {
		case "t":
			ts = v
		case "v1":
			v1 = v
		}
	}
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts + "."))
	m.Write(r.body)
	if want := hex.EncodeToString(m.Sum(nil)); ts == "" || !hmac.Equal([]byte(v1), []byte(want)) {
		t.Fatalf("signature %q does not verify against the body (want v1=%s)", r.sig, want)
	}
}

func (r *rig) subscribe(url string, events ...string) (Webhook, string) {
	r.t.Helper()
	w, secret, err := r.eng.CreateWebhook(context.Background(), r.tenant.ID, url, events)
	if err != nil {
		r.t.Fatal(err)
	}
	return w, secret
}

// emit writes an event the way the engine does.
func (r *rig) emit(typ string, payload any) {
	r.t.Helper()
	if err := addEvent(context.Background(), r.pool, r.tenant.ID, "00000000-0000-0000-0000-000000000001", nil, typ, payload); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) deliveries(status string) int {
	return r.count(`SELECT count(*) FROM webhook_deliveries WHERE status = $1`, status)
}

// An approval opening is the case the feature exists for: a person hears of
// it, signed, once, from the real engine path.
func TestWebhook_ApprovalOpeningSendsOneSignedPost(t *testing.T) {
	rc := newReceiver(t)
	r, _ := hitlRig(t, withClient, fakellm.Script(writeThenSend))
	_, secret := r.subscribe(rc.srv.URL, "approval")
	r.run()
	ag := r.start("a", "write, then send")
	r.waitStatus(ag.ID, StatusWaiting, wait)
	eventually(t, "the webhook to be delivered", wait, func() bool { return r.deliveries("delivered") == 1 })

	got := rc.requests()
	if len(got) != 1 {
		t.Fatalf("receiver got %d requests, want 1 (only approval was subscribed, not the status changes)", len(got))
	}
	verify(t, secret, got[0])
	var ev struct {
		Type     string
		TenantID string `json:"tenant_id"`
		AgentID  string `json:"agent_id"`
		Payload  struct {
			Func string `json:"func"`
		}
	}
	if err := json.Unmarshal(got[0].body, &ev); err != nil {
		t.Fatal(err)
	}
	if ev.Type != "approval" || ev.TenantID != r.tenant.ID || ev.AgentID != ag.ID || ev.Payload.Func != "countSend" {
		t.Fatalf("body = %s", got[0].body)
	}
	if got[0].id == "" {
		t.Fatal("no Webhook-Id header")
	}
}

func TestWebhook_RetriesKeepTheSameWebhookId(t *testing.T) {
	rc := newReceiver(t)
	rc.status = func(n int) int {
		if n <= 2 {
			return 500
		}
		return 200
	}
	r := newRig(t, withClient)
	_, secret := r.subscribe(rc.srv.URL, "approval")
	r.emit("approval", map[string]any{"func": "send"})
	d := r.eng.webhooks()
	ctx := context.Background()

	for attempt := 1; attempt <= 3; attempt++ {
		if n, err := d.runOnce(ctx); err != nil || n != 1 {
			t.Fatalf("attempt %d: runOnce = %d, %v; want 1 delivery", attempt, n, err)
		}
		if attempt < 3 {
			if r.deliveries("pending") != 1 {
				t.Fatalf("attempt %d: delivery should still be pending", attempt)
			}
			// Not due until the backoff has passed: the next pass takes nothing.
			if n, _ := d.runOnce(ctx); n != 0 {
				t.Fatalf("a failed delivery was retried at once (took %d)", n)
			}
			if r.count(`SELECT count(*) FROM webhook_deliveries WHERE next_attempt_at > now() + interval '1 second'`) != 1 {
				t.Fatal("a failed delivery was not pushed out by a backoff")
			}
			if _, err := r.pool.Exec(ctx, `UPDATE webhook_deliveries SET next_attempt_at = now()`); err != nil {
				t.Fatal(err)
			}
		}
	}
	got := rc.requests()
	if len(got) != 3 || got[0].id != got[1].id || got[1].id != got[2].id {
		t.Fatalf("requests = %+v, want three with one Webhook-Id", got)
	}
	for _, g := range got {
		verify(t, secret, g)
	}
	if r.deliveries("delivered") != 1 {
		t.Fatal("delivery is not marked delivered")
	}
	var attempts int
	_ = r.pool.QueryRow(ctx, `SELECT attempts FROM webhook_deliveries`).Scan(&attempts)
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
}

func TestWebhook_GivesUpAfterTwelveAttempts(t *testing.T) {
	rc := newReceiver(t)
	rc.status = func(int) int { return 503 }
	r := newRig(t, withClient)
	r.subscribe(rc.srv.URL, "approval")
	r.emit("approval", map[string]any{})
	ctx := context.Background()
	if _, err := r.pool.Exec(ctx, `UPDATE webhook_deliveries SET attempts = $1`, webhookMaxAttempts-1); err != nil {
		t.Fatal(err)
	}
	if n, err := r.eng.webhooks().runOnce(ctx); err != nil || n != 1 {
		t.Fatalf("runOnce = %d, %v", n, err)
	}
	var status, lastErr string
	_ = r.pool.QueryRow(ctx, `SELECT status, last_error FROM webhook_deliveries`).Scan(&status, &lastErr)
	if status != "failed" || !strings.Contains(lastErr, "503") {
		t.Fatalf("status %q, last_error %q; want failed with the receiver's code", status, lastErr)
	}
}

func TestWebhook_OnlySubscribedEventsOfOwnTenantAreSent(t *testing.T) {
	rc := newReceiver(t)
	r := newRig(t, withClient)
	r.subscribe(rc.srv.URL, "input")
	other, _, err := r.eng.CreateTenant(context.Background(), "other")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.eng.CreateWebhook(context.Background(), other.ID, rc.srv.URL, nil); err != nil {
		t.Fatal(err)
	}
	r.emit("approval", map[string]any{})
	r.emit("step", map[string]any{}) // never notifiable
	if n := r.count(`SELECT count(*) FROM webhook_deliveries wd JOIN webhooks w ON w.id = wd.webhook_id WHERE w.tenant_id = $1`, r.tenant.ID); n != 0 {
		t.Fatalf("unsubscribed event made %d deliveries", n)
	}
	// The other tenant subscribed to everything, but to its own events only;
	// approval here was ours.
	if n := r.count(`SELECT count(*) FROM webhook_deliveries`); n != 0 {
		t.Fatalf("deliveries = %d, want 0 (tenant isolation, and step is not notifiable)", n)
	}
	if n, _ := r.eng.webhooks().runOnce(context.Background()); n != 0 || len(rc.requests()) != 0 {
		t.Fatal("something was sent")
	}
	r.emit("input", map[string]any{})
	r.emit("effect_failed", map[string]any{})
	if n := r.count(`SELECT count(*) FROM webhook_deliveries`); n != 1 {
		t.Fatalf("deliveries = %d, want 1 (input only)", n)
	}
}

func TestWebhook_RolledBackEventAnnouncesNothing(t *testing.T) {
	r := newRig(t, withClient)
	r.subscribe("http://example.invalid/hook", "approval")
	ctx := context.Background()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := addEvent(ctx, tx, r.tenant.ID, "00000000-0000-0000-0000-000000000001", nil, "approval", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n := r.count(`SELECT count(*) FROM webhook_deliveries`); n != 0 {
		t.Fatalf("deliveries = %d after rollback, want 0", n)
	}
	r.emit("approval", map[string]any{})
	if n := r.count(`SELECT count(*) FROM webhook_deliveries`); n != 1 {
		t.Fatalf("deliveries = %d after commit, want 1", n)
	}
}

// Two dispatchers racing over one backlog (two processes in production) must
// send each delivery once.
func TestWebhook_TwoDispatchersSendEachDeliveryOnce(t *testing.T) {
	rc := newReceiver(t)
	r := newRig(t, withClient)
	r.subscribe(rc.srv.URL, "approval")
	const total = 70
	for i := 0; i < total; i++ {
		r.emit("approval", map[string]any{"n": i})
	}
	second := newEngine(t, r.pool, r.llm, withClient)
	ctx := context.Background()
	var wg sync.WaitGroup
	for _, e := range []*Engine{r.eng, second} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d := e.webhooks()
			for {
				n, err := d.runOnce(ctx)
				if err != nil {
					t.Error(err)
					return
				}
				if n == 0 {
					return
				}
			}
		}()
	}
	wg.Wait()
	seen := map[string]int{}
	for _, g := range rc.requests() {
		seen[g.id]++
	}
	if len(seen) != total {
		t.Fatalf("receiver saw %d distinct deliveries, want %d", len(seen), total)
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("delivery %s was sent %d times", id, n)
		}
	}
	if r.deliveries("delivered") != total {
		t.Fatalf("delivered = %d, want %d", r.deliveries("delivered"), total)
	}
}

func TestWebhook_PayloadIsRedactedBeforeItLeaves(t *testing.T) {
	rc := newReceiver(t)
	r := newRig(t, func(o *Options) {
		withClient(o)
		o.Redactor = redact.New([]string{"hunter2"}, []string{"[SECRET]"})
	})
	r.subscribe(rc.srv.URL, "approval")
	r.emit("approval", map[string]any{"question": "send the password hunter2?"})
	if n, err := r.eng.webhooks().runOnce(context.Background()); err != nil || n != 1 {
		t.Fatalf("runOnce = %d, %v", n, err)
	}
	body := string(rc.requests()[0].body)
	if strings.Contains(body, "hunter2") || !strings.Contains(body, "[SECRET]") {
		t.Fatalf("body = %s", body)
	}
}

func TestWebhook_SecretIsShownOnceAndNeverListed(t *testing.T) {
	r := newRig(t, withClient)
	w, secret := r.subscribe("http://example.invalid/hook")
	if !strings.HasPrefix(secret, "whsec_") || len(secret) < 40 {
		t.Fatalf("secret = %q", secret)
	}
	list, err := r.eng.Webhooks(context.Background(), r.tenant.ID)
	if err != nil || len(list) != 1 || list[0].ID != w.ID {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if fmt.Sprintf("%+v", list) != fmt.Sprintf("%+v", []Webhook{w}) || strings.Contains(fmt.Sprintf("%+v", list), secret) {
		t.Fatalf("the listing leaks or differs: %+v", list)
	}
	if len(w.Events) != len(WebhookEvents) {
		t.Fatalf("default events = %v, want all of %v", w.Events, WebhookEvents)
	}
}

func TestWebhook_DeleteStopsAndDropsPending(t *testing.T) {
	rc := newReceiver(t)
	r := newRig(t, withClient)
	w, _ := r.subscribe(rc.srv.URL, "approval")
	r.emit("approval", map[string]any{})
	ctx := context.Background()
	other, _, _ := r.eng.CreateTenant(ctx, "other")
	if err := r.eng.DeleteWebhook(ctx, other.ID, w.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another tenant's delete = %v, want ErrNotFound", err)
	}
	if err := r.eng.DeleteWebhook(ctx, r.tenant.ID, w.ID); err != nil {
		t.Fatal(err)
	}
	if n, _ := r.eng.webhooks().runOnce(ctx); n != 0 || len(rc.requests()) != 0 {
		t.Fatal("a deleted webhook was called")
	}
	r.emit("approval", map[string]any{})
	if n := r.count(`SELECT count(*) FROM webhook_deliveries`); n != 1 {
		t.Fatalf("a deleted webhook got a new delivery (%d rows total)", n)
	}
	if err := r.eng.DeleteWebhook(ctx, r.tenant.ID, w.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete = %v, want ErrNotFound", err)
	}
	if list, _ := r.eng.Webhooks(ctx, r.tenant.ID); len(list) != 0 {
		t.Fatalf("list after delete = %+v", list)
	}
}

func TestWebhook_CreateValidatesTheURLAndEvents(t *testing.T) {
	r := newRig(t, nil) // default client: https only
	ctx := context.Background()
	for _, u := range []string{
		"http://example.com/hook", "https://", "/relative", "https://user:pw@example.com/hook",
		"https://127.0.0.1/hook", "https://[::ffff:10.0.0.1]/hook", "https://169.254.169.254/latest",
	} {
		if _, _, err := r.eng.CreateWebhook(ctx, r.tenant.ID, u, nil); !errors.Is(err, ErrInvalidWebhook) {
			t.Errorf("CreateWebhook(%q) = %v, want ErrInvalidWebhook", u, err)
		}
	}
	if _, _, err := r.eng.CreateWebhook(ctx, r.tenant.ID, "https://example.com/hook", []string{"step"}); !errors.Is(err, ErrInvalidWebhook) {
		t.Errorf("an event that is not notifiable: %v", err)
	}
	if _, _, err := r.eng.CreateWebhook(ctx, r.tenant.ID, "https://example.com/hook", []string{"approval", "approval"}); err != nil {
		t.Errorf("a plain https url: %v", err)
	}
}

func TestBlockedWebhookAddr(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "127.8.8.8", "::1", "10.0.0.1", "172.16.5.4", "192.168.1.1", "fd00::1", "fc00::1",
		"169.254.169.254", "fe80::1", "0.0.0.0", "::", "224.0.0.1", "ff02::1", "100.64.0.1", "100.127.255.254",
		"::ffff:127.0.0.1", "::ffff:10.1.2.3", "::ffff:169.254.169.254", "::ffff:100.64.0.1",
		"255.255.255.255", "64:ff9b::7f00:1", "2002:7f00:1::1", "fe80::1%eth0",
	}
	for _, s := range blocked {
		if !blockedWebhookAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s is allowed, want blocked", s)
		}
	}
	for _, s := range []string{"93.184.216.34", "8.8.8.8", "100.63.255.255", "100.128.0.1", "2606:4700:4700::1111", "::ffff:8.8.8.8"} {
		if blockedWebhookAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s is blocked, want allowed", s)
		}
	}
}

// The default client is what runs in production, so it is tested against real
// sockets: a literal loopback address, a host name that resolves to loopback
// (what DNS rebinding looks like to the dialer), and IPv6 loopback.
func TestDefaultWebhookClientRefusesInternalAddresses(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(srv.Close)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	client := defaultWebhookClient()
	for _, host := range []string{"127.0.0.1", "localhost", "[::1]", "[::ffff:127.0.0.1]"} {
		resp, err := client.Post("http://"+host+":"+port, "application/json", strings.NewReader("{}"))
		if err == nil {
			resp.Body.Close()
			t.Errorf("%s: the default client connected", host)
			continue
		}
		if !errors.Is(err, errWebhookTarget) {
			// [::1] may be unroutable on a host without IPv6; the dial still
			// must not have succeeded, which hits below checks.
			t.Logf("%s refused with %v", host, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("the receiver was reached %d times", hits.Load())
	}
	if _, err := client.Post("http://127.0.0.1:"+port, "application/json", nil); !errors.Is(err, errWebhookTarget) {
		t.Fatalf("loopback error = %v, want errWebhookTarget", err)
	}
}

// A redirect is the usual way past an address check on the first URL. The
// transport is swapped for a plain one here only so the first hop can be a
// loopback test server; the client's redirect policy is the default's own.
func TestDefaultWebhookClientDoesNotFollowRedirects(t *testing.T) {
	var internal atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { internal.Add(1) }))
	t.Cleanup(target.Close)
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	client := defaultWebhookClient()
	client.Transport = http.DefaultTransport
	resp, err := client.Post(redirector.URL, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || internal.Load() != 0 {
		t.Fatalf("status %d, internal hits %d: the redirect was followed", resp.StatusCode, internal.Load())
	}

	// And as a delivery: a 302 is a failure the dispatcher retries, not a success.
	r := newRig(t, func(o *Options) { o.WebhookClient = client })
	r.subscribe(redirector.URL, "approval")
	r.emit("approval", map[string]any{})
	if n, _ := r.eng.webhooks().runOnce(context.Background()); n != 1 || r.deliveries("delivered") != 0 || internal.Load() != 0 {
		t.Fatalf("a redirect counted as delivered or was followed (delivered %d, internal %d)", r.deliveries("delivered"), internal.Load())
	}
}

func TestWebhookBackoff(t *testing.T) {
	want := map[int]time.Duration{1: 2 * time.Second, 2: 4 * time.Second, 5: 32 * time.Second, 11: 2048 * time.Second, 12: time.Hour, 40: time.Hour}
	for n, d := range want {
		if got := webhookBackoff(n); got != d {
			t.Errorf("backoff(%d) = %s, want %s", n, got, d)
		}
	}
}
