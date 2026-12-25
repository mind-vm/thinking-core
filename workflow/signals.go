package workflow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mind-vm/thinking-core/sandbox"
)

const (
	// maxSignalPayloadBytes bounds one signal's payload. It is stored, and
	// delivered into the script's state through a step.
	maxSignalPayloadBytes = 64 << 10
	// maxBufferedSignals bounds what one instance holds that no signal() has
	// taken. A sender that cannot be slowed otherwise grows the table without
	// end, and a script that waits for another name would never use them.
	maxBufferedSignals = 100
	maxIdempotencyKey  = 200
	maxCorrelationKey  = 200
)

// ErrSignalBufferFull is a refused signal: the instance already holds
// maxBufferedSignals that nothing has taken. It is an ErrState, and a client
// that wants to tell it from the others (a 429) can ask for it.
var ErrSignalBufferFull = fmt.Errorf("%w: the instance already holds %d signals that no signal() has taken", ErrState, maxBufferedSignals)

// ErrSignalConflict is a second message under an idempotency key that already
// belongs to another one.
var ErrSignalConflict = fmt.Errorf("%w: the idempotency key was used for a different signal", ErrState)

// ErrSignalTooLarge is a payload over what a signal may carry. It is an
// ErrInvalid too, so a caller that does not care keeps its one check; one that
// answers over HTTP can tell a 413 from the other refusals.
var ErrSignalTooLarge = errors.New("workflow: signal payload too large")

type tooLargeError struct{ InvalidError }

func (e *tooLargeError) Is(target error) bool {
	return target == ErrSignalTooLarge || e.InvalidError.Is(target)
}

func tooLargef(format string, args ...any) error {
	return &tooLargeError{InvalidError{Msg: fmt.Sprintf(format, args...)}}
}

// SignalSpec is a signal to send. It addresses one instance, either by id or
// by the business key it has among the live instances of a definition.
type SignalSpec struct {
	InstanceID string
	Definition string
	Key        string

	Name string
	// Payload is a JSON object; empty is {}.
	Payload json.RawMessage
	// IdempotencyKey makes a retry of this send the same signal. The key is the
	// tenant's: using it for a different message is an ErrState.
	IdempotencyKey string
	// Source is "api" (the default) or "webhook".
	Source string
	By     Actor
}

// Signal is a signal as stored.
type Signal struct {
	ID             int64
	InstanceID     string
	Name           string
	Payload        json.RawMessage
	Source         string
	SentBy         string
	IdempotencyKey string
	CreatedAt      time.Time
	ConsumedAt     *time.Time
	ConsumedSeq    *int64
	ConsumedIndex  *int

	// hash is what an idempotency key's retry is compared with.
	hash []byte

	// Delivered is set on what Signal returns: the instance was waiting for
	// this name and was woken (or, paused, holds the delivery) by this send.
	// False says it is buffered for a later signal(), which is as good.
	Delivered bool
	// Duplicate is set when the send repeated an idempotency key that was
	// already used for this same message; nothing was written.
	Duplicate bool
}

// eventReason is the reason an agent suspended at an event is waiting: the
// signal wait is the one wait that is not for agents, and everything that
// reads "what is it waiting for" (the status, a resume, the deadline job)
// asks here. An unreadable payload keeps the answer that held before signals
// existed.
func eventReason(s *sandbox.Suspension) string {
	if s == nil {
		return ReasonAgents
	}
	var p struct {
		Mode string `json:"mode"`
	}
	if json.Unmarshal(s.Payload, &p) == nil {
		switch p.Mode {
		case waitModeSignal:
			return ReasonSignal
		case waitModeConnection:
			return ReasonConnection
		}
	}
	return ReasonAgents
}

// signalValue is what a signal wait delivers the script: {payload, timedOut}.
// A timeout carries a null payload. The simulator builds its deliveries here
// too, so a workflow that passes in a simulation cannot meet another shape in
// production.
func signalValue(payload json.RawMessage, timedOut bool) json.RawMessage {
	if len(payload) == 0 || timedOut {
		payload = json.RawMessage("null")
	}
	b, err := json.Marshal(struct {
		Payload  json.RawMessage `json:"payload"`
		TimedOut bool            `json:"timedOut"`
	}{payload, timedOut})
	if err != nil {
		// The payload came out of a json column; it cannot be invalid.
		panic("workflow: signal value: " + err.Error())
	}
	return b
}

// normalizeSignalPayload is the payload as it is stored and hashed: a JSON
// object, canonical, at most maxSignalPayloadBytes. Empty is {}: a signal is
// often only the fact that something happened.
func normalizeSignalPayload(raw json.RawMessage) (json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return json.RawMessage("{}"), nil
	}
	// Cheap refusal first, so that nothing large is parsed; the size that
	// counts is the canonical one, below.
	if len(raw) > 4*maxSignalPayloadBytes {
		return nil, tooLargef("the payload is %d bytes, over the %d a signal may carry; send what the workflow needs, not everything", len(raw), maxSignalPayloadBytes)
	}
	canon, err := canonicalPayload(raw)
	if err != nil {
		return nil, invalidf("the payload must be a JSON object: %v", err)
	}
	if canon[0] != '{' {
		return nil, invalidf("the payload must be a JSON object, got %s; wrap it, as {\"value\": ...}", payloadKind(canon))
	}
	if len(canon) > maxSignalPayloadBytes {
		return nil, tooLargef("the payload is %d bytes, over the %d a signal may carry; send what the workflow needs, not everything", len(canon), maxSignalPayloadBytes)
	}
	return canon, nil
}

// canonicalPayload is canonicalJSON without HTML escaping. json.Marshal writes
// < > & as six bytes each, so a payload checked at 64 KiB could grow far past
// it, and past the cap on what one call may return, between the check and the
// delivery.
func canonicalPayload(raw json.RawMessage) (json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("more than one JSON value")
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// deliveredSize is how big the gate counts a signal wait's result: it marshals
// what the handler returns, escaping included, against the instance's cap on
// what one call may return. A signal that would exceed it is refused at the
// door: taking it would fail the instance that waits for it.
func deliveredSize(stored json.RawMessage) int {
	var v any
	if json.Unmarshal(signalValue(stored, false), &v) != nil {
		return 0
	}
	b, _ := json.Marshal(v)
	return len(b)
}

// checkDeliveredSize is the door's refusal of a stored payload that the gate
// would refuse once it is delivered. The simulator asks it too, so a scenario
// cannot send what the engine would turn away.
func checkDeliveredSize(def Definition, stored json.RawMessage) error {
	limit := defaultMaxResultBytes
	if n := def.Limits.MaxResultBytes; n > 0 && n < limit {
		limit = n
	}
	if n := deliveredSize(stored); n > limit {
		return tooLargef("the payload is %d bytes once delivered, over the %d bytes one call of %s@%d may return; send less", n, limit, def.ID, def.Version)
	}
	return nil
}

func payloadKind(b []byte) string {
	switch b[0] {
	case '[':
		return "an array"
	case '"':
		return "a string"
	case 'n':
		return "null"
	case 't', 'f':
		return "a boolean"
	}
	return "a number"
}

// checkKey refuses a business key that could not be addressed again: it is
// part of a URL path and of a log line.
func checkKey(def Definition, key string) error {
	switch {
	case key == "":
		return nil
	case def.Kind != KindWorkflow:
		return invalidf("%s is an agent; only a workflow instance has a key to be signalled by", def.ID)
	}
	return checkKeyShape(key)
}

// checkKeyShape is what a key may look like wherever it comes from (a start,
// an API call, correlate()).
func checkKeyShape(key string) error {
	switch {
	case key == "":
		return invalidf("the key must not be empty")
	case len(key) > maxCorrelationKey:
		return invalidf("the key is %d bytes, over the %d a key may have", len(key), maxCorrelationKey)
	case strings.ContainsFunc(key, func(r rune) bool { return r < 0x20 || r == 0x7f }):
		return invalidf("the key must not contain control characters")
	}
	return nil
}

// Signal sends a signal to one live instance. It decides under the instance's
// row lock, the lock a commit that leaves the instance waiting holds too, so
// that of a send and such a commit exactly one finds the other's work: either
// the commit sees the signal and takes it, or this finds the instance waiting
// and takes it for the wait. Neither can miss the other, and neither takes it
// twice.
//
// Signals are bound to the instance now and not to a key later: nothing is
// buffered for an instance that does not exist, and a key that names another
// instance next month does not inherit what was sent to this one.
func (e *Engine) Signal(ctx context.Context, tenantID string, spec SignalSpec) (Signal, error) {
	if spec.Source == SourceEngine {
		return Signal{}, invalidf("the source of a signal is api or webhook, got %q", spec.Source)
	}
	var out Signal
	err := e.withTx(ctx, func(tx pgx.Tx) error {
		var err error
		out, err = e.signalIn(ctx, tx, tenantID, spec)
		return err
	})
	return out, err
}

// signalIn is Signal inside the caller's transaction, for a state change that
// must wake an instance in the same commit: a signal sent after the commit
// can be lost to a crash in between, and one sent before it announces
// something that may not happen.
func (e *Engine) signalIn(ctx context.Context, tx pgx.Tx, tenantID string, spec SignalSpec) (Signal, error) {
	if !signalNameRe.MatchString(spec.Name) {
		return Signal{}, invalidf("the signal name must be 1 to 64 letters, digits, '_', '.' or '-', got %q", spec.Name)
	}
	payload, err := normalizeSignalPayload(spec.Payload)
	if err != nil {
		return Signal{}, err
	}
	if len(spec.IdempotencyKey) > maxIdempotencyKey {
		return Signal{}, invalidf("the idempotency key is %d bytes, over the %d it may have", len(spec.IdempotencyKey), maxIdempotencyKey)
	}
	switch spec.Source {
	case "":
		spec.Source = "api"
	case "api", "webhook", SourceEngine:
	default:
		return Signal{}, invalidf("the source of a signal is api or webhook, got %q", spec.Source)
	}
	if spec.Source != SourceEngine && (strings.HasPrefix(spec.Name, authoringSignalPrefix) || strings.HasPrefix(spec.IdempotencyKey, authoringKeyPrefix)) {
		return Signal{}, invalidf("signal names starting %q and idempotency keys starting %q are the engine's own", authoringSignalPrefix, authoringKeyPrefix)
	}
	byID, byKey := spec.InstanceID != "", spec.Definition != "" || spec.Key != ""
	switch {
	case byID == byKey:
		return Signal{}, invalidf("address the instance by its id, or by the definition and key it was started with")
	case byKey && (spec.Definition == "" || spec.Key == ""):
		return Signal{}, invalidf("to address an instance by its key, give the definition and the key")
	}
	sum := sha256.Sum256(payload)
	hash := append([]byte(spec.Name+"\x00"), sum[:]...)

	var out Signal
	err = func() error {
		id := spec.InstanceID
		// Before the instance is looked for or at: a retry of a send that went
		// through must get its answer after the instance has taken the signal
		// and ended, and after another instance took over the key.
		if spec.IdempotencyKey != "" {
			prev, found, err := signalByKey(ctx, tx, tenantID, spec.IdempotencyKey)
			if err != nil {
				return err
			}
			if found {
				same := prev.InstanceID == spec.InstanceID
				if byKey {
					err := tx.QueryRow(ctx,
						`SELECT true FROM agents WHERE id = $1 AND tenant_id = $2 AND definition_id = $3 AND correlation_key = $4`,
						prev.InstanceID, tenantID, spec.Definition, spec.Key).Scan(&same)
					if err != nil && !errors.Is(err, pgx.ErrNoRows) {
						return err
					}
				}
				return reuse(&out, prev, hash, same)
			}
		}
		if byKey {
			err := tx.QueryRow(ctx,
				`SELECT id::text FROM agents WHERE tenant_id = $1 AND definition_id = $2 AND correlation_key = $3
				   AND status NOT IN ('completed', 'failed', 'killed')`, tenantID, spec.Definition, spec.Key).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("%w: no live instance of %s has the key %q", ErrNotFound, spec.Definition, spec.Key)
			}
			if err != nil {
				return fmt.Errorf("workflow: find instance by key: %w", err)
			}
		}
		ag, err := lockAgent(ctx, tx, tenantID, id)
		if err != nil {
			return err
		}
		if byKey && (isEnded(ag.Status) || ag.CorrelationKey != spec.Key) {
			return fmt.Errorf("%w: no live instance of %s has the key %q", ErrNotFound, spec.Definition, spec.Key)
		}
		if ag.Kind != KindWorkflow {
			return invalidf("%s is an agent; only a workflow instance can wait for a signal", ag.ID)
		}
		if isEnded(ag.Status) {
			return fmt.Errorf("%w: the instance is %s", ErrState, ag.Status)
		}
		def, err := loadDefinition(ctx, tx, tenantID, ag.DefinitionID, ag.DefinitionVersion)
		if err != nil {
			return err
		}
		if !slices.Contains(def.Signals, spec.Name) {
			declared := "(none)"
			if len(def.Signals) > 0 {
				declared = strings.Join(def.Signals, ", ")
			}
			return invalidf("%q is not a signal %s@%d waits for (it declares: %s)", spec.Name, def.ID, def.Version, declared)
		}
		var buffered int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM signals WHERE agent_id = $1 AND consumed_at IS NULL`, ag.ID).Scan(&buffered); err != nil {
			return fmt.Errorf("workflow: count signals: %w", err)
		}
		// The signal the instance is waiting for goes through however full the
		// buffer is: it is not buffered, it is taken at once, and refusing it
		// would strand the instance behind signals it is not waiting for.
		if p, ok := waitOf(ag); buffered >= maxBufferedSignals && !(ok && p.Mode == waitModeSignal && p.Signal == spec.Name && len(ag.PendingResume) == 0) {
			return ErrSignalBufferFull
		}
		stored := e.redactJSON(payload)
		if err := checkDeliveredSize(def, stored); err != nil {
			return err
		}
		var idem *string
		if spec.IdempotencyKey != "" {
			idem = &spec.IdempotencyKey
		}
		err = tx.QueryRow(ctx,
			`INSERT INTO signals (tenant_id, agent_id, name, payload, payload_hash, source, sent_by, idempotency_key)
			 VALUES ($1, $2, $3, $4::json, $5, $6, $7, $8)
			 ON CONFLICT (tenant_id, idempotency_key) DO NOTHING
			 RETURNING id, created_at`,
			tenantID, ag.ID, spec.Name, string(stored), hash, spec.Source, spec.By.Name, idem).Scan(&out.ID, &out.CreatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			// A send with the same key committed between the look above and
			// the insert (it holds another instance's lock, not this one's).
			prev, found, err := signalByKey(ctx, tx, tenantID, spec.IdempotencyKey)
			if err != nil || !found {
				return fmt.Errorf("workflow: the idempotency key vanished: %v", err)
			}
			return reuse(&out, prev, hash, prev.InstanceID == ag.ID)
		}
		if err != nil {
			return fmt.Errorf("workflow: store signal: %w", err)
		}
		out.InstanceID, out.Name, out.Payload, out.Source, out.SentBy = ag.ID, spec.Name, stored, spec.Source, spec.By.Name
		out.IdempotencyKey = spec.IdempotencyKey
		if err := addEvent(ctx, tx, tenantID, ag.ID, nil, "signal_received", map[string]any{
			"signal_id": out.ID, "name": spec.Name, "source": spec.Source,
		}); err != nil {
			return err
		}
		delivered, err := e.deliverSignalToWaiter(ctx, tx, ag, spec.Name)
		out.Delivered = delivered
		return err
	}()
	return out, err
}

// reuse answers a send whose idempotency key is taken: the same message gets
// the stored signal back, another one is a conflict.
func reuse(out *Signal, prev Signal, hash []byte, sameTarget bool) error {
	if !sameTarget || !bytes.Equal(prev.hash, hash) {
		return ErrSignalConflict
	}
	prev.Duplicate = true
	*out = prev
	return nil
}

// deliverSignalToWaiter is the send side of the exchange: if the locked
// instance waits for exactly this name with no answer given yet, take the
// oldest signal of the name for that call and answer it. A paused instance
// keeps the answer for its resume, like a child's end. Anything else leaves the
// signal buffered, where the commit that next leaves the instance waiting at a
// signal() finds it.
func (e *Engine) deliverSignalToWaiter(ctx context.Context, tx pgx.Tx, ag Agent, name string) (bool, error) {
	if ag.Status != StatusWaiting && ag.Status != StatusPaused {
		return false, nil
	}
	p, ok := waitOf(ag)
	if !ok || p.Mode != waitModeSignal || p.Signal != name || len(ag.PendingResume) > 0 {
		return false, nil
	}
	got, err := e.consumeSignal(ctx, tx, ag, ag.Suspension.Call, name)
	if err != nil || got == nil {
		return false, err
	}
	resume := e.deliveredResume(ag.Suspension.Call, signalValue(got.Payload, false))
	if ag.Status == StatusWaiting {
		if err := e.wake(ctx, tx, ag, resume, "signal "+name); err != nil {
			return false, err
		}
	} else if _, err := tx.Exec(ctx,
		`UPDATE agents SET pending_resume = $2::json, version = version + 1, updated_at = now() WHERE id = $1`,
		ag.ID, jsonText(resume)); err != nil {
		return false, fmt.Errorf("workflow: keep signal for paused instance: %w", err)
	}
	return ag.Status == StatusWaiting, e.signalDeliveredEvent(ctx, tx, ag, got)
}

func (e *Engine) signalDeliveredEvent(ctx context.Context, tx pgx.Tx, ag Agent, s *Signal) error {
	seq := *s.ConsumedSeq
	return addEvent(ctx, tx, ag.TenantID, ag.ID, &seq, "signal_delivered", map[string]any{
		"signal_id": s.ID, "name": s.Name, "seq": *s.ConsumedSeq, "index": *s.ConsumedIndex,
	})
}

// consumeSignal gives the call the oldest unconsumed signal of the name, or
// nil when there is none. The caller holds the instance's row lock, and that
// is what keeps two evaluations from taking the same signal; the table's
// unique (agent, seq, index) is the second line, and refuses a call a second
// signal even if a caller forgot the lock.
//
// A call that already took one is given that one again and nothing more: an
// evaluation that is repeated (a commit that was rolled back and tried again
// after the row was already updated cannot happen, but a retry that reads the
// same call must not eat a second signal) is the same answer.
func (e *Engine) consumeSignal(ctx context.Context, tx pgx.Tx, ag Agent, call sandbox.CallRef, name string) (*Signal, error) {
	s := &Signal{InstanceID: ag.ID}
	var payload string
	err := tx.QueryRow(ctx,
		`SELECT id, name, payload::text, created_at, consumed_at, consumed_seq, consumed_index
		 FROM signals WHERE agent_id = $1 AND consumed_seq = $2 AND consumed_index = $3`,
		ag.ID, call.Seq, call.Index).Scan(&s.ID, &s.Name, &payload, &s.CreatedAt, &s.ConsumedAt, &s.ConsumedSeq, &s.ConsumedIndex)
	if err == nil {
		s.Payload = json.RawMessage(payload)
		return s, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("workflow: read consumed signal: %w", err)
	}
	err = tx.QueryRow(ctx,
		`UPDATE signals SET consumed_at = now(), consumed_seq = $3, consumed_index = $4
		 WHERE id = (SELECT id FROM signals WHERE agent_id = $1 AND name = $2 AND consumed_at IS NULL ORDER BY id LIMIT 1)
		 RETURNING id, name, payload::text, created_at, consumed_at, consumed_seq, consumed_index`,
		ag.ID, name, call.Seq, call.Index).Scan(&s.ID, &s.Name, &payload, &s.CreatedAt, &s.ConsumedAt, &s.ConsumedSeq, &s.ConsumedIndex)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("workflow: take signal: %w", err)
	}
	s.Payload = json.RawMessage(payload)
	return s, nil
}

// signalByKey reads the signal an idempotency key belongs to.
func signalByKey(ctx context.Context, tx pgx.Tx, tenantID, key string) (Signal, bool, error) {
	var s Signal
	var payload string
	err := tx.QueryRow(ctx,
		`SELECT id, agent_id::text, name, payload::text, payload_hash, source, sent_by, created_at, consumed_at, consumed_seq, consumed_index
		 FROM signals WHERE tenant_id = $1 AND idempotency_key = $2`, tenantID, key).
		Scan(&s.ID, &s.InstanceID, &s.Name, &payload, &s.hash, &s.Source, &s.SentBy, &s.CreatedAt, &s.ConsumedAt, &s.ConsumedSeq, &s.ConsumedIndex)
	if errors.Is(err, pgx.ErrNoRows) {
		return Signal{}, false, nil
	}
	if err != nil {
		return Signal{}, false, fmt.Errorf("workflow: read signal by key: %w", err)
	}
	s.Payload, s.IdempotencyKey = json.RawMessage(payload), key
	return s, true, nil
}

// Signals lists the signals sent to an instance, oldest first, consumed or not,
// up to one page. A caller that can hold more than a page uses SignalsPage.
func (e *Engine) Signals(ctx context.Context, tenantID, instanceID string) ([]Signal, error) {
	return e.SignalsPage(ctx, tenantID, instanceID, 0, maxPage)
}

// SignalsPage is the signals with an id above after, oldest first, at most
// limit of them (0 or less, or more than a page, is a page). Ids only grow,
// so the last id seen is a cursor that stays valid while new signals arrive;
// a position in a list would shift under the reader.
func (e *Engine) SignalsPage(ctx context.Context, tenantID, instanceID string, after int64, limit int) ([]Signal, error) {
	if err := notFoundIfNotUUID(tenantID, instanceID); err != nil {
		return nil, err
	}
	if after < 0 {
		return nil, invalidf("after must not be negative")
	}
	if limit <= 0 || limit > maxPage {
		limit = maxPage
	}
	if _, err := e.Get(ctx, tenantID, instanceID); err != nil {
		return nil, err
	}
	rows, err := e.pool.Query(ctx,
		`SELECT id, agent_id::text, name, payload::text, source, sent_by, coalesce(idempotency_key, ''), created_at, consumed_at, consumed_seq, consumed_index
		 FROM signals WHERE tenant_id = $1 AND agent_id = $2 AND id > $3 ORDER BY id LIMIT $4`, tenantID, instanceID, after, limit)
	if err != nil {
		return nil, fmt.Errorf("workflow: list signals: %w", err)
	}
	defer rows.Close()
	out := []Signal{}
	for rows.Next() {
		var s Signal
		var payload string
		if err := rows.Scan(&s.ID, &s.InstanceID, &s.Name, &payload, &s.Source, &s.SentBy, &s.IdempotencyKey, &s.CreatedAt, &s.ConsumedAt, &s.ConsumedSeq, &s.ConsumedIndex); err != nil {
			return nil, err
		}
		s.Payload = json.RawMessage(payload)
		out = append(out, s)
	}
	return out, rows.Err()
}
