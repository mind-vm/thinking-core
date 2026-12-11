package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/mind-vm/thinking-core/agentrun"
	"github.com/mind-vm/thinking-core/workflow"
)

// frameOf renders a feed entry as the agentrun wire event, so a client that
// reads `agentloop serve` reads this too. Steps keep their tool arguments;
// engine events (status, approval, input, warning) carry their fields as
// args, and their type names say what they are.
func frameOf(ev workflow.Event) agentrun.Event {
	out := agentrun.Event{Type: ev.Type}
	var fields map[string]any
	if err := json.Unmarshal(ev.Payload, &fields); err != nil {
		return out
	}
	if c, ok := fields["content"].(string); ok {
		out.Content = c
	}
	if ev.Seq != nil {
		// A step: its arguments are the interesting part, the rest is
		// bookkeeping the log already has.
		if a, ok := fields["tool_args"].(map[string]any); ok && len(a) > 0 {
			out.Args = a
		}
		return out
	}
	delete(fields, "content")
	if len(fields) > 0 {
		out.Args = fields
	}
	return out
}

// writeFrame writes one SSE frame. The id is the events cursor, which is what
// a reconnecting client sends back as Last-Event-ID.
func writeFrame(w http.ResponseWriter, id int64, ev agentrun.Event) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", id, ev.Type, b)
	return err
}

// stream serves GET /v1/agents/{id}/stream: the agent's events after the
// cursor from the table, then live ones as the hub wakes it.
//
// The table is read before every wait and after every wake-up, so a missed
// NOTIFY costs latency (up to one heartbeat) and never an event. Ids are
// assigned at insert and an agent's events are all written under its row
// lock, so within one agent they become visible in id order and a cursor
// cannot skip one.
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	tenant, id := tenantOf(r), r.PathValue("id")
	if !validID(id) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	var after int64
	cursor := r.Header.Get("Last-Event-ID")
	if cursor == "" {
		cursor = r.URL.Query().Get("after")
	}
	if cursor != "" {
		n, err := strconv.ParseInt(cursor, 10, 64)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "Last-Event-ID must be a non-negative event id")
			return
		}
		after = n
	}
	if _, err := s.eng.Get(r.Context(), tenant, id); err != nil {
		s.fail(w, err)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming is not supported by this connection")
		return
	}
	// Subscribed before the first read: an event committed between the read
	// and the subscription would otherwise wait for the next heartbeat.
	wake, unsubscribe := s.hub.Subscribe(id)
	defer unsubscribe()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	// Proxies that buffer would defeat the point of the endpoint.
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	tick := time.NewTicker(s.heartbeat)
	defer tick.Stop()
	for {
		for {
			evs, err := s.eng.Events(r.Context(), tenant, id, after, 200)
			if err != nil {
				if r.Context().Err() == nil {
					s.log.Error("workflow/api: read events", "agent", id, "error", err)
				}
				return
			}
			for _, ev := range evs {
				if err := writeFrame(w, ev.ID, frameOf(ev)); err != nil {
					return
				}
				after = ev.ID
			}
			flusher.Flush()
			if len(evs) < 200 {
				break
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-wake:
		case <-tick.C:
			// A comment frame keeps idle proxies from closing the
			// connection, and the loop re-reads the table, which is the
			// safety net under a lost NOTIFY.
			if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}
