package workflow

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/mind-vm/thinking-core/workflow/pgstore"
)

// Webhooks exist so that someone hears an approval is waiting. They are a
// table and a loop in this package rather than River jobs: a delivery row is
// written in the transaction that wrote the event, which a job insert could
// also do, but a job would take a queue slot, a retry policy and a rescue
// path of its own for what is a short, idempotent HTTP POST with a fixed
// backoff. The row is the queue; SKIP LOCKED is the claim.

// WebhookEvents are the event types a webhook may subscribe to. Everything
// else in the feed is the agent's own steps, which would send a request per
// thought. effect_failed is listed before the outbox that emits it exists in
// every build: a subscription to a type nothing writes yet is harmless.
var WebhookEvents = []string{"approval", "approval_reminder", "approval_handed_over", "approval_postponed", "approval_decided", "input", "status", "effect_failed", "effect_unclear", "effect_resolved", "effect_blocked", "connection_needed", "watched"}

const (
	webhookChannel     = "workflow_webhooks"
	webhookMaxAttempts = 12
	webhookBatch       = 20
	webhookParallel    = 8
	// webhookLease is how long a claimed delivery is invisible to others. It
	// must exceed what a batch can take: 20 sends in 8 lanes at the client's
	// 10s timeout is 30s.
	webhookLease = time.Minute
)

// ErrInvalidWebhook wraps what CreateWebhook refuses about its input.
var ErrInvalidWebhook = errors.New("workflow: invalid webhook")

func invalidWebhook(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidWebhook, fmt.Sprintf(format, a...))
}

// Webhook is a subscription. The secret is not part of it: it exists only in
// CreateWebhook's return value.
type Webhook struct {
	ID        string
	TenantID  string
	URL       string
	Events    []string
	CreatedAt time.Time
}

// CreateWebhook subscribes url to events (all of WebhookEvents when none are
// given) and returns the secret that signs its deliveries. The secret is
// shown here and never again.
func (e *Engine) CreateWebhook(ctx context.Context, tenantID, rawURL string, events []string) (Webhook, string, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return Webhook{}, "", err
	}
	if err := e.checkWebhookURL(rawURL); err != nil {
		return Webhook{}, "", err
	}
	if len(events) == 0 {
		events = slices.Clone(WebhookEvents)
	}
	for _, ev := range events {
		if !slices.Contains(WebhookEvents, ev) {
			return Webhook{}, "", invalidWebhook("unknown event %q: choose from %s", ev, strings.Join(WebhookEvents, ", "))
		}
	}
	events = slices.Compact(slices.Sorted(slices.Values(events)))
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return Webhook{}, "", fmt.Errorf("workflow: webhook secret: %w", err)
	}
	secret := "whsec_" + hex.EncodeToString(raw[:])
	w := Webhook{TenantID: tenantID, URL: rawURL, Events: events}
	err := e.pool.QueryRow(ctx,
		`INSERT INTO webhooks (tenant_id, url, secret, events) VALUES ($1, $2, $3, $4) RETURNING id::text, created_at`,
		tenantID, rawURL, secret, events).Scan(&w.ID, &w.CreatedAt)
	if err != nil {
		return Webhook{}, "", fmt.Errorf("workflow: create webhook: %w", err)
	}
	return w, secret, nil
}

// checkWebhookURL refuses what can be known without a connection. The dial
// guard is what actually protects the network; this is the early, readable
// error. https is required of the default client because the signature proves
// who sent a request, not that nobody read it; a host that brings its own
// client has taken over that decision.
func (e *Engine) checkWebhookURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return invalidWebhook("the url must be absolute, like https://example.com/hook")
	}
	if u.User != nil {
		return invalidWebhook("the url must not carry a user or password: the secret signs the request")
	}
	if e.opts.WebhookClient == nil {
		if u.Scheme != "https" {
			return invalidWebhook("the url must use https")
		}
		if ip, err := netip.ParseAddr(u.Hostname()); err == nil && blockedWebhookAddr(ip) {
			return invalidWebhook("%v: %s", errWebhookTarget, u.Hostname())
		}
	} else if u.Scheme != "https" && u.Scheme != "http" {
		return invalidWebhook("the url must use http or https")
	}
	return nil
}

// Webhooks lists the tenant's active subscriptions, never their secrets.
func (e *Engine) Webhooks(ctx context.Context, tenantID string) ([]Webhook, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return nil, err
	}
	rows, err := e.pool.Query(ctx,
		`SELECT id::text, tenant_id::text, url, events, created_at FROM webhooks
		 WHERE tenant_id = $1 AND disabled_at IS NULL ORDER BY created_at, id`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("workflow: list webhooks: %w", err)
	}
	defer rows.Close()
	out := []Webhook{}
	for rows.Next() {
		var w Webhook
		if err := rows.Scan(&w.ID, &w.TenantID, &w.URL, &w.Events, &w.CreatedAt); err != nil {
			return nil, fmt.Errorf("workflow: list webhooks: %w", err)
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// DeleteWebhook ends a subscription. What it had not yet delivered is
// dropped: whoever deletes a webhook has stopped wanting to be told.
func (e *Engine) DeleteWebhook(ctx context.Context, tenantID, id string) error {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return err
	}
	if err := notFoundIfNotUUID(id); err != nil {
		return err
	}
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("workflow: delete webhook: %w", err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	tag, err := tx.Exec(ctx, `UPDATE webhooks SET disabled_at = now() WHERE id = $1 AND tenant_id = $2 AND disabled_at IS NULL`, id, tenantID)
	if err != nil {
		return fmt.Errorf("workflow: delete webhook: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if _, err := tx.Exec(ctx,
		`UPDATE webhook_deliveries SET status = 'failed', last_error = 'webhook deleted' WHERE webhook_id = $1 AND status = 'pending'`, id); err != nil {
		return fmt.Errorf("workflow: delete webhook: %w", err)
	}
	return tx.Commit(ctx)
}

// queueWebhooks is called by addEvent inside the event's own transaction. It
// is pure SQL on purpose: the event paths have no engine to hand it. The NOTIFY
// is sent only when a row was made, so tenants without subscribers cost the
// dispatchers nothing, and it is delivered only if the transaction commits.
func queueWebhooks(ctx context.Context, q pgstore.Querier, tenantID string, eventID int64, typ string) error {
	if !slices.Contains(WebhookEvents, typ) {
		return nil
	}
	tag, err := q.Exec(ctx,
		`INSERT INTO webhook_deliveries (webhook_id, event_id)
		 SELECT id, $2 FROM webhooks WHERE tenant_id = $1 AND disabled_at IS NULL AND $3 = ANY(events)`,
		tenantID, eventID, typ)
	if err != nil {
		return fmt.Errorf("workflow: queue webhooks: %w", err)
	}
	if tag.RowsAffected() > 0 {
		if _, err := q.Exec(ctx, `SELECT pg_notify($1, '')`, webhookChannel); err != nil {
			return fmt.Errorf("workflow: notify webhooks: %w", err)
		}
	}
	return nil
}

// dispatcher sends due deliveries. Any number run, in any process: a claim
// pushes next_attempt_at out under FOR UPDATE SKIP LOCKED, so one delivery
// belongs to one dispatcher at a time, and a dispatcher that dies mid-send
// leaves a row that becomes due again when the lease ends.
type dispatcher struct {
	e      *Engine
	client *http.Client
	tick   time.Duration
}

// webhookEvent is the body of a POST. id is the event's id, stable for every
// subscriber; Webhook-Id (a header) is the delivery's, stable across retries
// of one subscriber's copy, which is what a receiver deduplicates on.
type webhookEvent struct {
	ID        int64           `json:"id"`
	Type      string          `json:"type"`
	TenantID  string          `json:"tenant_id"`
	AgentID   string          `json:"agent_id"`
	Seq       *int64          `json:"seq"`
	CreatedAt time.Time       `json:"created_at"`
	Payload   json.RawMessage `json:"payload"`
}

type claimed struct {
	deliveryID int64
	attempts   int
	url        string
	secret     string
	ev         webhookEvent
}

// claim takes up to webhookBatch due deliveries. Deliveries of a disabled
// webhook are left alone (DeleteWebhook already failed them).
func (d *dispatcher) claim(ctx context.Context) ([]claimed, error) {
	rows, err := d.e.pool.Query(ctx,
		`WITH due AS (
		     SELECT dl.id FROM webhook_deliveries dl JOIN webhooks w ON w.id = dl.webhook_id
		     WHERE dl.status = 'pending' AND dl.next_attempt_at <= now() AND w.disabled_at IS NULL
		     ORDER BY dl.next_attempt_at, dl.id LIMIT $1
		     FOR UPDATE OF dl SKIP LOCKED
		 ), upd AS (
		     UPDATE webhook_deliveries dl SET attempts = dl.attempts + 1, next_attempt_at = now() + $2::interval
		     FROM due WHERE dl.id = due.id
		     RETURNING dl.id, dl.webhook_id, dl.event_id, dl.attempts
		 )
		 SELECT upd.id, upd.attempts, w.url, w.secret, e.id, e.type, e.tenant_id::text, e.agent_id::text, e.seq, e.created_at, e.payload::text
		 FROM upd JOIN webhooks w ON w.id = upd.webhook_id JOIN events e ON e.id = upd.event_id
		 ORDER BY upd.id`,
		webhookBatch, fmt.Sprintf("%d seconds", int(webhookLease/time.Second)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []claimed
	for rows.Next() {
		var c claimed
		var payload string
		if err := rows.Scan(&c.deliveryID, &c.attempts, &c.url, &c.secret, &c.ev.ID, &c.ev.Type, &c.ev.TenantID, &c.ev.AgentID,
			&c.ev.Seq, &c.ev.CreatedAt, &payload); err != nil {
			return nil, err
		}
		c.ev.Payload = json.RawMessage(payload)
		out = append(out, c)
	}
	return out, rows.Err()
}

// runOnce claims and sends one batch and reports how many it took, so the
// loop can go straight on while there is a backlog.
func (d *dispatcher) runOnce(ctx context.Context) (int, error) {
	batch, err := d.claim(ctx)
	if err != nil {
		return 0, err
	}
	var wg sync.WaitGroup
	lanes := make(chan struct{}, webhookParallel)
	for _, c := range batch {
		lanes <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-lanes }()
			d.finish(ctx, c, d.deliver(ctx, c))
		}()
	}
	wg.Wait()
	return len(batch), nil
}

// sign is the signature a receiver recomputes: HMAC-SHA256 over "t.body", the
// timestamp inside the MAC so a captured request cannot be replayed with a new
// one.
func sign(secret string, t int64, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(strconv.FormatInt(t, 10)))
	m.Write([]byte("."))
	m.Write(body)
	return fmt.Sprintf("t=%d,v1=%s", t, hex.EncodeToString(m.Sum(nil)))
}

// deliver is send inside its span. The span carries the delivery, never the
// url (the tenant's) or the body; the error is redacted like every other.
func (d *dispatcher) deliver(ctx context.Context, c claimed) error {
	ctx, span := d.e.tracer.Start(ctx, spanWebhookDeliver, trace.WithAttributes(
		attribute.String("workflow.tenant_id", c.ev.TenantID),
		attribute.String("workflow.agent_id", c.ev.AgentID),
		attribute.String("workflow.event_type", c.ev.Type),
		attribute.Int64("workflow.delivery_id", c.deliveryID),
		attribute.Int("workflow.attempt", c.attempts),
	))
	defer span.End()
	err := d.send(ctx, c)
	d.e.failSpan(span, err)
	return err
}

func (d *dispatcher) send(ctx context.Context, c claimed) error {
	// The feed is already stored redacted; running the redactor again costs
	// little and means a secret that entered an event by a path nobody
	// anticipated still does not leave the process.
	ev := c.ev
	ev.Payload = d.e.redactJSON(ev.Payload)
	ev.CreatedAt = ev.CreatedAt.UTC()
	body, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "thinking-core-workflow")
	req.Header.Set("Webhook-Id", strconv.FormatInt(c.deliveryID, 10))
	req.Header.Set("Webhook-Signature", sign(c.secret, d.e.now().Unix(), body))
	resp, err := d.client.Do(req)
	if err != nil {
		// A *url.Error repeats the URL, and the URL is the tenant's; the
		// cause says what went wrong.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// The body is not kept: it is the receiver's text and may echo ours.
		return fmt.Errorf("receiver answered %d", resp.StatusCode)
	}
	return nil
}

// webhookBackoff is the wait after the nth failed attempt: 2s, 4s, ... capped
// at an hour. Twelve attempts span about a day.
func webhookBackoff(attempts int) time.Duration {
	return min(time.Duration(1<<min(attempts, 20))*time.Second, time.Hour)
}

func (d *dispatcher) finish(ctx context.Context, c claimed, sendErr error) {
	// The send may have ended because the engine is stopping; the outcome is
	// still worth recording, and the lease covers a process that dies first.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	var err error
	switch {
	case sendErr == nil:
		_, err = d.e.pool.Exec(ctx,
			`UPDATE webhook_deliveries SET status = 'delivered', delivered_at = now(), last_error = NULL WHERE id = $1`, c.deliveryID)
	case c.attempts >= webhookMaxAttempts:
		_, err = d.e.pool.Exec(ctx,
			`UPDATE webhook_deliveries SET status = 'failed', last_error = $2 WHERE id = $1`, c.deliveryID, sendErr.Error())
	default:
		_, err = d.e.pool.Exec(ctx,
			`UPDATE webhook_deliveries SET next_attempt_at = now() + $3::interval, last_error = $2 WHERE id = $1`,
			c.deliveryID, sendErr.Error(), fmt.Sprintf("%d milliseconds", webhookBackoff(c.attempts).Milliseconds()))
	}
	if err != nil {
		d.e.log.Error("workflow: record webhook delivery", "delivery", c.deliveryID, "error", err)
	}
}

// loop runs until ctx ends. A notification makes it look now; the ticker is
// for retries that come due, and for a notification the listener missed.
func (d *dispatcher) loop(ctx context.Context) {
	wake := make(chan struct{}, 1)
	go listenWebhooks(ctx, d.e.pool, d.e.log, wake)
	t := time.NewTicker(d.tick)
	defer t.Stop()
	for {
		for ctx.Err() == nil {
			n, err := d.runOnce(ctx)
			if err != nil {
				if ctx.Err() == nil {
					d.e.log.Warn("workflow: webhook dispatch", "error", err)
				}
				break
			}
			if n < webhookBatch {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-wake:
		}
	}
}

func listenWebhooks(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger, wake chan<- struct{}) {
	for ctx.Err() == nil {
		err := func() error {
			conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
			if err != nil {
				return err
			}
			defer conn.Close(context.WithoutCancel(ctx))
			if _, err := conn.Exec(ctx, "LISTEN "+webhookChannel); err != nil {
				return err
			}
			for {
				if _, err := conn.WaitForNotification(ctx); err != nil {
					return err
				}
				select {
				case wake <- struct{}{}:
				default:
				}
			}
		}()
		if err != nil && ctx.Err() == nil {
			log.Warn("workflow: webhook listener lost its connection", "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}
}

func (e *Engine) webhooks() *dispatcher {
	d := &dispatcher{e: e, client: e.opts.WebhookClient, tick: 5 * time.Second}
	if d.client == nil {
		d.client = defaultWebhookClient()
	}
	if e.hooks.webhookTick > 0 {
		d.tick = e.hooks.webhookTick
	}
	return d
}
