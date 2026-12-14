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
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// InboundMaxBody is what an incoming call may carry: a signal payload is at
	// most 64 KiB canonical, and the rest is the envelope and the escaping that
	// canonical form can undo. Checked before the signature, so the HMAC never
	// runs over more than this.
	InboundMaxBody = 320 << 10

	maxInboundID   = 200
	maxInboundSig  = 2048
	maxInboundSigs = 4
	inboundSkew    = 5 * time.Minute
	inboundOverlap = 24 * time.Hour
	inboundKept    = 7 * 24 * time.Hour
)

// inboundUnauthorized is the one answer to everything a caller who cannot
// prove itself could learn from: an unknown tenant, a malformed id, a stale
// time, a wrong signature. Byte for byte the same, so it is no oracle.
var inboundUnauthorized = json.RawMessage(`{"error":"unauthorized"}`)

// inboundIDRe has no dot: the MAC is over id and body joined by dots, and a dot
// in the id would let one signed message be read as another with the split
// moved.
var inboundIDRe = regexp.MustCompile(`^[A-Za-z0-9_:-]{1,200}$`)

// InboundSecret is a signing secret as listed: never the value, which exists
// only in RotateInboundSecret's return.
type InboundSecret struct {
	ID        string
	CreatedAt time.Time
	// ExpiresAt is nil for the current secret.
	ExpiresAt *time.Time
}

// RotateInboundSecret makes a new signing secret and returns it, once. The
// current one stays valid for 24 hours, so a sender can switch without a gap;
// an older one that was still in its window ends now, so that at most two
// secrets verify at any time.
func (e *Engine) RotateInboundSecret(ctx context.Context, tenantID string) (InboundSecret, string, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return InboundSecret{}, "", err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return InboundSecret{}, "", fmt.Errorf("workflow: inbound secret: %w", err)
	}
	secret := "whin_" + hex.EncodeToString(raw[:])
	out := InboundSecret{}
	err := e.withTx(ctx, func(tx pgx.Tx) error {
		now := e.now()
		// Two rotations at once would each see one active secret and leave
		// three; the tenant row serialises them.
		var locked string
		if err := tx.QueryRow(ctx, `SELECT id::text FROM tenants WHERE id = $1 FOR UPDATE`, tenantID).Scan(&locked); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE inbound_secrets SET expires_at = $2 WHERE tenant_id = $1 AND expires_at IS NOT NULL AND expires_at > $2`, tenantID, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE inbound_secrets SET expires_at = $2 WHERE tenant_id = $1 AND expires_at IS NULL`, tenantID, now.Add(inboundOverlap)); err != nil {
			return err
		}
		return tx.QueryRow(ctx,
			`INSERT INTO inbound_secrets (tenant_id, secret, created_at) VALUES ($1, $2, $3) RETURNING id::text, created_at`,
			tenantID, secret, now).Scan(&out.ID, &out.CreatedAt)
	})
	if err != nil {
		return InboundSecret{}, "", err
	}
	return out, secret, nil
}

// InboundSecrets lists the secrets that still verify, newest first.
func (e *Engine) InboundSecrets(ctx context.Context, tenantID string) ([]InboundSecret, error) {
	if err := notFoundIfNotUUID(tenantID); err != nil {
		return nil, err
	}
	rows, err := e.pool.Query(ctx,
		`SELECT id::text, created_at, expires_at FROM inbound_secrets
		 WHERE tenant_id = $1 AND (expires_at IS NULL OR expires_at > $2) ORDER BY created_at DESC, id`, tenantID, e.now())
	if err != nil {
		return nil, err
	}
	out := []InboundSecret{}
	for rows.Next() {
		var s InboundSecret
		if err := rows.Scan(&s.ID, &s.CreatedAt, &s.ExpiresAt); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// purgeInboundMessages drops ids older than inboundKept.
func (e *Engine) purgeInboundMessages(ctx context.Context) (int64, error) {
	tag, err := e.pool.Exec(ctx, `DELETE FROM inbound_messages WHERE received_at < $1`, e.now().Add(-inboundKept))
	return tag.RowsAffected(), err
}

// inboundMAC is what a sender computes: HMAC-SHA256 over "t.id.body". The id is
// inside it so a captured body cannot be replayed under a fresh id (which would
// start a second instance), and the time so it cannot be replayed later.
func inboundMAC(secret string, t int64, id string, body []byte) []byte {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(strconv.FormatInt(t, 10)))
	m.Write([]byte("."))
	m.Write([]byte(id))
	m.Write([]byte("."))
	m.Write(body)
	return m.Sum(nil)
}

// parseInboundSignature reads "t=<unix>,v1=<hex>[,v1=<hex>...]". Several v1 are
// how a sender signs with both secrets during a rotation. Anything else, an
// unknown part included, fails: the header is the sender's to get exactly right.
func parseInboundSignature(h string) (t int64, sigs [][]byte, ok bool) {
	if h == "" || len(h) > maxInboundSig {
		return 0, nil, false
	}
	seenT := false
	for _, part := range strings.Split(h, ",") {
		k, v, found := strings.Cut(strings.TrimSpace(part), "=")
		switch {
		case !found:
			return 0, nil, false
		case k == "t" && !seenT:
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n <= 0 {
				return 0, nil, false
			}
			t, seenT = n, true
		case k == "v1":
			b, err := hex.DecodeString(v)
			if err != nil || len(b) != sha256.Size || len(sigs) >= maxInboundSigs {
				return 0, nil, false
			}
			sigs = append(sigs, b)
		default:
			return 0, nil, false
		}
	}
	return t, sigs, seenT && len(sigs) > 0
}

// verifyInbound is true when one of the signatures is the MAC of one of the
// secrets. It compares every pair without stopping at the first match, so the
// time taken does not say which secret or signature was right.
func verifyInbound(secrets []string, id string, t int64, body []byte, sigs [][]byte, now time.Time) bool {
	d := now.Sub(time.Unix(t, 0))
	if d < -inboundSkew || d > inboundSkew {
		return false
	}
	ok := false
	for _, s := range secrets {
		mac := inboundMAC(s, t, id, body)
		for _, sig := range sigs {
			if hmac.Equal(mac, sig) {
				ok = true
			}
		}
	}
	return ok
}

// InboundUnauthorizedBody is the one body every failure to prove identity gets,
// for the caller that answers before it has read the request body.
const InboundUnauthorizedBody = `{"error":"unauthorized"}`

// InboundHeadersOK is the part of the check that needs only the headers, so
// that a caller can refuse before it reads a body a slow or hostile sender
// would drip.
func (e *Engine) InboundHeadersOK(tenantID string, h http.Header) bool {
	_, _, _, _, ok := e.inboundHeaders(tenantID, h, e.now())
	return ok
}

// inboundHeaders is everything about a call that is known without the body or
// the database. The tenant comes back in its one canonical (lower-case) form:
// the same uuid in another case would otherwise be another idempotency key and
// another instance id, so one signed start could run several times.
func (e *Engine) inboundHeaders(tenantID string, h http.Header, now time.Time) (tenant, id string, t int64, sigs [][]byte, ok bool) {
	id = h.Get("Webhook-Id")
	if !uuidRe.MatchString(tenantID) || !inboundIDRe.MatchString(id) {
		return "", "", 0, nil, false
	}
	t, sigs, ok = parseInboundSignature(h.Get("Webhook-Signature"))
	if !ok {
		return "", "", 0, nil, false
	}
	if d := now.Sub(time.Unix(t, 0)); d < -inboundSkew || d > inboundSkew {
		return "", "", 0, nil, false
	}
	return strings.ToLower(tenantID), id, t, sigs, true
}

type inboundEnvelope struct {
	Action   string          `json:"action"`
	Workflow string          `json:"workflow"`
	Key      string          `json:"key"`
	Instance string          `json:"instance"`
	Input    json.RawMessage `json:"input"`
	Signal   string          `json:"signal"`
	Payload  json.RawMessage `json:"payload"`
}

func inboundReply(status int, v map[string]any) (int, json.RawMessage, error) {
	b, err := json.Marshal(v)
	return status, b, err
}

func inboundError(status int, format string, a ...any) (int, json.RawMessage, error) {
	return inboundReply(status, map[string]any{"error": fmt.Sprintf(format, a...)})
}

// Inbound handles one call to /hooks/{tenant}: it proves who sent it, then does
// what the envelope says if the workflow's published version allows that. It
// returns the status and the JSON body to answer with; an error is only ours
// (a database that failed), never the caller's.
//
// The order is the point. Everything that needs no database is checked first
// and answers the same 401, so that an unauthenticated caller costs a hash and
// teaches nothing; only then are the tenant's secrets read. Nothing here logs
// the body or a secret.
func (e *Engine) Inbound(ctx context.Context, tenantID string, h http.Header, body []byte) (int, json.RawMessage, error) {
	unauthorized := func() (int, json.RawMessage, error) { return http.StatusUnauthorized, inboundUnauthorized, nil }
	if len(body) > InboundMaxBody {
		return inboundError(http.StatusRequestEntityTooLarge, "the body is over the %d bytes a call may carry", InboundMaxBody)
	}
	now := e.now()
	tenantID, id, t, sigs, ok := e.inboundHeaders(tenantID, h, now)
	if !ok {
		return unauthorized()
	}
	rows, err := e.pool.Query(ctx,
		`SELECT secret FROM inbound_secrets WHERE tenant_id = $1 AND (expires_at IS NULL OR expires_at > $2)`, tenantID, now)
	if err != nil {
		return 0, nil, err
	}
	secrets, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, nil, err
	}
	// An unknown tenant has no secrets; a dummy one keeps the work the same,
	// and its result is thrown away, since anyone can compute that MAC.
	known := len(secrets) > 0
	if !known {
		secrets = []string{"-"}
	}
	if !verifyInbound(secrets, id, t, body, sigs, now) || !known {
		return unauthorized()
	}

	sum := sha256.Sum256(body)
	var prevHash []byte
	var prevResp json.RawMessage
	err = e.pool.QueryRow(ctx,
		`SELECT body_hash, response FROM inbound_messages WHERE tenant_id = $1 AND message_id = $2`, tenantID, id).Scan(&prevHash, &prevResp)
	switch {
	case err == nil:
		if !bytes.Equal(prevHash, sum[:]) {
			return inboundError(http.StatusConflict, "the Webhook-Id %q was already used for a different body; a retry must send the same body, a new message needs a new id", id)
		}
		var m map[string]any
		if json.Unmarshal(prevResp, &m) != nil {
			m = map[string]any{}
		}
		m["duplicate"] = true
		return inboundReply(http.StatusOK, m)
	case !errors.Is(err, pgx.ErrNoRows):
		return 0, nil, err
	}

	var env inboundEnvelope
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&env); err != nil || dec.More() {
		return inboundError(http.StatusBadRequest, `the body must be {"action":"start","workflow",...} or {"action":"signal","workflow","key" or "instance","signal",...}`)
	}
	var status int
	var resp json.RawMessage
	switch env.Action {
	case "start":
		status, resp, err = e.inboundStart(ctx, tenantID, id, env)
	case "signal":
		status, resp, err = e.inboundSignal(ctx, tenantID, id, env)
	default:
		return inboundError(http.StatusBadRequest, `the action must be "start" or "signal"`)
	}
	if err != nil || status >= 300 {
		return status, resp, err
	}
	// Only an answer that took effect is remembered: a refusal is not a
	// message the sender must not repeat, and a later retry may succeed.
	if _, err := e.pool.Exec(ctx,
		`INSERT INTO inbound_messages (tenant_id, message_id, body_hash, response, received_at) VALUES ($1, $2, $3, $4::json, $5)
		 ON CONFLICT DO NOTHING`, tenantID, id, sum[:], string(resp), now); err != nil {
		return 0, nil, err
	}
	return status, resp, nil
}

// inboundFixedID is the instance a start with this message id creates, so a
// retry that races the first (before its answer is stored) finds the same row
// and not a second instance.
func inboundFixedID(tenantID, messageID string) string {
	sum := sha256.Sum256([]byte("inbound\x00" + tenantID + "\x00" + messageID))
	b := sum[:16]
	b[6] = b[6]&0x0f | 0x50
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func (e *Engine) inboundStart(ctx context.Context, tenantID, messageID string, env inboundEnvelope) (int, json.RawMessage, error) {
	if env.Workflow == "" || env.Instance != "" || env.Signal != "" || len(env.Payload) > 0 {
		return inboundError(http.StatusBadRequest, `a start is {"action":"start","workflow":NAME,"key"?,"input"}`)
	}
	forbidden := func() (int, json.RawMessage, error) {
		return inboundError(http.StatusForbidden, "%s does not accept starts by webhook: its latest version needs triggers.webhook.start", env.Workflow)
	}
	def, err := loadDefinition(ctx, e.pool, tenantID, env.Workflow, 0)
	if errors.Is(err, ErrNotFound) {
		return forbidden()
	}
	if err != nil {
		return 0, nil, err
	}
	if def.Kind != KindWorkflow || def.Triggers.Webhook == nil || !def.Triggers.Webhook.Start {
		return forbidden()
	}
	input := env.Input
	if len(bytes.TrimSpace(input)) == 0 {
		input = json.RawMessage("null")
	}
	ag, err := e.Start(ctx, tenantID, StartSpec{Definition: def.ID, Version: def.Version, Input: input, Foreign: true, Key: env.Key, Origin: OriginWebhook, OriginRef: messageID,
		fixedID: inboundFixedID(tenantID, messageID)})
	if err != nil {
		return inboundFailure(err)
	}
	return inboundReply(http.StatusAccepted, map[string]any{"action": "start", "workflow": def.ID, "version": def.Version, "instance": ag.ID})
}

func (e *Engine) inboundSignal(ctx context.Context, tenantID, messageID string, env inboundEnvelope) (int, json.RawMessage, error) {
	if env.Signal == "" || len(env.Input) > 0 || (env.Instance == "") == (env.Key == "") {
		return inboundError(http.StatusBadRequest, `a signal is {"action":"signal","signal":NAME,"payload"?} to "instance" or to "workflow" and "key"`)
	}
	if env.Instance != "" && !uuidRe.MatchString(env.Instance) || env.Instance == "" && env.Workflow == "" {
		return inboundError(http.StatusBadRequest, `address the instance by its "instance" id, or by "workflow" and "key"`)
	}
	// The pinned version decides, so who may signal an instance is what its
	// own version declared, not what a later version says.
	var instance string
	var defID string
	var defVersion int
	var err error
	if env.Instance != "" {
		err = e.pool.QueryRow(ctx,
			`SELECT id::text, definition_id, definition_version FROM agents WHERE tenant_id = $1 AND id = $2`, tenantID, env.Instance).Scan(&instance, &defID, &defVersion)
	} else {
		err = e.pool.QueryRow(ctx,
			`SELECT id::text, definition_id, definition_version FROM agents WHERE tenant_id = $1 AND definition_id = $2 AND correlation_key = $3
			   AND status NOT IN ('completed', 'failed', 'killed')`, tenantID, env.Workflow, env.Key).Scan(&instance, &defID, &defVersion)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return inboundError(http.StatusNotFound, "no such instance")
	}
	if err != nil {
		return 0, nil, err
	}
	if env.Workflow != "" && env.Workflow != defID {
		return inboundError(http.StatusNotFound, "no such instance")
	}
	def, err := loadDefinition(ctx, e.pool, tenantID, defID, defVersion)
	if err != nil {
		return 0, nil, err
	}
	if def.Triggers.Webhook == nil || !slices.Contains(def.Triggers.Webhook.Signals, env.Signal) {
		return inboundError(http.StatusForbidden, "%s@%d does not accept the signal %q by webhook: list it in triggers.webhook.signals", defID, defVersion, env.Signal)
	}
	sig, err := e.Signal(ctx, tenantID, SignalSpec{InstanceID: instance, Name: env.Signal, Payload: env.Payload,
		IdempotencyKey: "webhook:" + messageID, Source: "webhook", By: Actor{Name: "webhook"}})
	if err != nil {
		return inboundFailure(err)
	}
	return inboundReply(http.StatusAccepted, map[string]any{"action": "signal", "instance": instance, "signal": env.Signal, "delivered": sig.Delivered})
}

// inboundFailure maps what the engine refused onto what the sender can act on;
// anything else is ours and is returned as the error.
func inboundFailure(err error) (int, json.RawMessage, error) {
	// The sentinels' own text ("workflow: not possible in the current state: ")
	// is ours; the sender gets the sentence after it.
	msg := err.Error()
	for _, s := range []error{ErrState, ErrInvalid, ErrQuota, ErrNotFound} {
		msg = strings.TrimPrefix(msg, s.Error()+": ")
	}
	msg = strings.TrimPrefix(msg, "workflow: ")
	switch {
	case errors.Is(err, ErrNotFound):
		return inboundError(http.StatusNotFound, "no such instance")
	case errors.Is(err, ErrInvalid), errors.Is(err, ErrInvalidDefinition):
		return inboundError(http.StatusBadRequest, "%s", msg)
	case errors.Is(err, ErrQuota):
		return inboundError(http.StatusTooManyRequests, "%s", msg)
	case errors.Is(err, ErrState):
		return inboundError(http.StatusConflict, "%s", msg)
	}
	return 0, nil, err
}
