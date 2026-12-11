package api

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Channel is the NOTIFY channel the engine writes to in the transaction that
// appends an event.
const Channel = "workflow_events"

// Hub turns the database's NOTIFY into wake-ups for the streams of this
// process. One connection listens however many clients are watching: LISTEN
// is per connection, so a connection per stream would spend the pool on idle
// sockets.
//
// A wake-up carries no data. NOTIFY is neither queued for a listener that is
// away nor guaranteed to be complete, so a stream that trusted it for content
// would lose events across a reconnect; the events table is the record, and
// the wake-up only says when to look at it again.
type Hub struct {
	pool *pgxpool.Pool
	log  *slog.Logger

	mu   sync.Mutex
	subs map[string]map[chan struct{}]struct{}
	// ready is closed once the first LISTEN is in place.
	ready chan struct{}
	once  sync.Once
}

// NewHub returns a hub; Run starts it.
func NewHub(pool *pgxpool.Pool, log *slog.Logger) *Hub {
	if log == nil {
		log = slog.Default()
	}
	return &Hub{pool: pool, log: log, subs: map[string]map[chan struct{}]struct{}{}, ready: make(chan struct{})}
}

// Ready is closed when the hub is listening: events appended after that are
// signalled. A stream that subscribed earlier still catches up, because it
// reads the table before it waits.
func (h *Hub) Ready() <-chan struct{} { return h.ready }

// Subscribe returns a channel that receives a value, coalesced, whenever the
// agent has a new event, and a function that ends the subscription.
func (h *Hub) Subscribe(agentID string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	if h.subs[agentID] == nil {
		h.subs[agentID] = map[chan struct{}]struct{}{}
	}
	h.subs[agentID][ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs[agentID], ch)
		if len(h.subs[agentID]) == 0 {
			delete(h.subs, agentID)
		}
		h.mu.Unlock()
	}
}

func (h *Hub) wake(agentID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs[agentID] {
		select {
		case ch <- struct{}{}:
		default: // one wake-up is already pending, and it covers this one
		}
	}
}

func (h *Hub) wakeAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, set := range h.subs {
		for ch := range set {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
}

// Run listens until ctx ends, reconnecting after a lost connection. After
// each reconnect every stream is woken: whatever was notified while the
// connection was down was not delivered.
func (h *Hub) Run(ctx context.Context) {
	for ctx.Err() == nil {
		err := h.listen(ctx)
		if ctx.Err() != nil {
			return
		}
		h.log.Warn("workflow/api: event listener lost its connection", "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (h *Hub) listen(ctx context.Context) error {
	// Outside the pool: a pooled connection would go back to someone else
	// with the subscription still on it.
	conn, err := pgx.ConnectConfig(ctx, h.pool.Config().ConnConfig)
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	if _, err := conn.Exec(ctx, "LISTEN "+Channel); err != nil {
		return err
	}
	h.once.Do(func() { close(h.ready) })
	h.wakeAll()
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		h.wake(n.Payload)
	}
}
