package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/flowstate"
)

// writeRunFrame writes one RunMessage the way Flowit's EventSource transport
// reads it: no `event:` line, because a named event never reaches
// `onmessage`, and every frame is a complete message on one data line.
func writeRunFrame(w http.ResponseWriter, id int64, m flowstate.RunMessage) error {
	if err := m.Valid(); err != nil {
		// A client drops an invalid message without a word; failing here
		// puts the bug where it can be seen.
		return fmt.Errorf("invalid run message: %w", err)
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "id: %d\ndata: %s\n\n", id, b)
	return err
}

// streamFlowit serves GET /v1/workflows/instances/{id}/flowit: the instance's
// diagram state as Flowit's run protocol, live.
//
// There is no cursor. Each connection opens with run.start and the whole
// current picture, then sends only what changed. The client's Last-Event-ID
// is therefore not honoured: a reconnect starts the picture over, which is
// what run.start tells the client to do. The picture is re-folded from the
// table on every wake and heartbeat, so a lost NOTIFY costs latency, never a
// node.
func (s *Server) streamFlowit(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	tenant := tenantOf(r)
	// The runner names the run itself and drops messages of any other; the
	// instance ID is only the answer for a client that did not.
	runID := r.URL.Query().Get("runId")
	if runID == "" {
		runID = id
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming is not supported by this connection")
		return
	}
	// Subscribed before the first fold, as in stream: a commit between the
	// two would wait for the heartbeat otherwise.
	wake, unsubscribe := s.hub.Subscribe(id)
	defer unsubscribe()

	st, view, err := s.eng.FlowRun(r.Context(), tenant, id)
	if err != nil {
		s.fail(w, err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	var n int64
	send := func(ms ...flowstate.RunMessage) bool {
		for _, m := range ms {
			n++
			if err := writeRunFrame(w, n, m); err != nil {
				if r.Context().Err() == nil {
					s.log.Error("workflow/api: flowit stream", "instance", id, "error", err)
				}
				return false
			}
		}
		flusher.Flush()
		return true
	}
	if !send(flowstate.RunMessage{Type: flowstate.TypeRunStart, RunID: runID}) {
		return
	}
	var prev flowstate.State
	tick := time.NewTicker(s.heartbeat)
	defer tick.Stop()
	for {
		if !send(flowstate.Diff(prev, st, runID)...) {
			return
		}
		prev = st
		if end, ok := runEnd(runID, st, view); ok {
			send(end)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-wake:
		case <-tick.C:
			if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
		if st, view, err = s.eng.FlowRun(r.Context(), tenant, id); err != nil {
			if r.Context().Err() == nil {
				s.log.Error("workflow/api: flowit fold", "instance", id, "error", err)
			}
			return
		}
	}
}

// runEnd is the closing message of a finished instance. A failure names the
// nodes in error, so the client's log says where to look without the diagram.
func runEnd(runID string, st flowstate.State, v workflow.AgentView) (flowstate.RunMessage, bool) {
	switch v.Status {
	case "completed":
		return flowstate.RunMessage{Type: flowstate.TypeRunEnd, RunID: runID}, true
	case "failed":
		var ids []string
		for id, n := range st.Nodes {
			if n.Status == flowstate.StatusError {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
		msg := "failed"
		if len(ids) > 0 {
			msg += ": " + strings.Join(ids, ", ")
		}
		return flowstate.RunMessage{Type: flowstate.TypeRunError, RunID: runID, Message: msg}, true
	case "killed":
		return flowstate.RunMessage{Type: flowstate.TypeRunError, RunID: runID, Message: "stopped"}, true
	}
	return flowstate.RunMessage{}, false
}
