package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/mind-vm/thinking-core/workflow"
)

// signalerRole is the role a principal needs to send signals. A signal moves
// a workflow forward and carries data the script then reads, which is more
// than a read and less than the tenant token's power: the system that tells
// an instance "the invoice was paid" should hold only this.
const signalerRole = "signaler"

// maxSignalBody is the engine's cap on a payload (64 KiB, canonical) with room
// for what JSON escaping adds before it is canonical, and for the envelope. A
// body past it is refused before it is read: it cannot be a payload the
// engine would take.
const maxSignalBody = 4*(64<<10) + 4<<10

// signaler lets the tenant's own token and principals holding the signaler
// role through.
func (s *Server) signaler(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a := actorOf(r)
		if !a.Admin && !slices.Contains(a.Roles, signalerRole) {
			writeError(w, http.StatusForbidden, "this needs the tenant token or the "+signalerRole+" role")
			return
		}
		next(w, r)
	}
}

type signalJSON struct {
	ID             int64           `json:"id"`
	InstanceID     string          `json:"instance_id"`
	Name           string          `json:"name"`
	Payload        json.RawMessage `json:"payload"`
	Source         string          `json:"source"`
	SentBy         string          `json:"sent_by"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
	ConsumedAt     *time.Time      `json:"consumed_at,omitempty"`
	ConsumedSeq    *int64          `json:"consumed_seq,omitempty"`
	ConsumedIndex  *int            `json:"consumed_index,omitempty"`
}

func signalOf(s workflow.Signal) signalJSON {
	return signalJSON{ID: s.ID, InstanceID: s.InstanceID, Name: s.Name, Payload: s.Payload, Source: s.Source,
		SentBy: s.SentBy, IdempotencyKey: s.IdempotencyKey, CreatedAt: s.CreatedAt,
		ConsumedAt: s.ConsumedAt, ConsumedSeq: s.ConsumedSeq, ConsumedIndex: s.ConsumedIndex}
}

// sentSignalJSON is what a send answers: the signal, and what became of it.
// Delivered says the instance was waiting and has been woken; false is not a
// failure, the signal is buffered for the signal() that will want it. A
// duplicate is a retry of a send that had gone through, and nothing was
// written again.
type sentSignalJSON struct {
	signalJSON
	Delivered bool `json:"delivered"`
	Duplicate bool `json:"duplicate"`
}

// signalBody is the body of both send routes; key is read by the one that
// addresses an instance by its business key.
type signalBody struct {
	Key            string          `json:"key"`
	Name           string          `json:"name"`
	Payload        json.RawMessage `json:"payload"`
	IdempotencyKey string          `json:"idempotency_key"`
}

// failSignal is fail with the answers a send has of its own: a payload that is
// too big is a 413, a refused payload or name a 422 (the request is well
// formed JSON and says something the workflow cannot take), and a full buffer
// a 429 so a sender knows to slow down and not that the instance is gone.
func (s *Server) failSignal(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, workflow.ErrSignalTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, err.Error())
	case errors.Is(err, workflow.ErrInvalid):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, workflow.ErrSignalBufferFull):
		writeError(w, http.StatusTooManyRequests, err.Error())
	default:
		s.fail(w, err)
	}
}

func (s *Server) sendSignal(w http.ResponseWriter, r *http.Request, byKey bool) {
	spec := workflow.SignalSpec{By: actorOf(r)}
	if byKey {
		spec.Definition = r.PathValue("definition")
	} else {
		id, ok := pathAgent(w, r)
		if !ok {
			return
		}
		spec.InstanceID = id
	}
	var req signalBody
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSignalBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		switch {
		case errors.As(err, &tooBig):
			writeError(w, http.StatusRequestEntityTooLarge, "the body is over the size a signal may have; send what the workflow needs, not everything")
		case errors.Is(err, io.EOF):
			writeError(w, http.StatusBadRequest, "a signal needs a body with a name")
		default:
			writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		}
		return
	}
	if !byKey && req.Key != "" {
		// Not ignored: a client that sent both thinks it addressed the instance
		// by its key, and would otherwise be right only by luck.
		writeError(w, http.StatusBadRequest, "key is for the route of a definition; this route addresses the instance by its id")
		return
	}
	spec.Key, spec.Name, spec.Payload, spec.IdempotencyKey = req.Key, req.Name, req.Payload, req.IdempotencyKey
	if byKey && req.Key == "" {
		writeError(w, http.StatusBadRequest, "key is required")
		return
	}
	sig, err := s.eng.Signal(r.Context(), tenantOf(r), spec)
	if err != nil {
		s.failSignal(w, err)
		return
	}
	out := sentSignalJSON{signalJSON: signalOf(sig), Delivered: sig.Delivered, Duplicate: sig.Duplicate}
	if sig.Duplicate {
		// The stored signal does not remember how it went; whether the
		// instance has taken it is what a retrying sender wants to know.
		out.Delivered = sig.ConsumedAt != nil
	}
	writeJSON(w, http.StatusAccepted, out)
}

func (s *Server) signalInstance(w http.ResponseWriter, r *http.Request) { s.sendSignal(w, r, false) }
func (s *Server) signalByKey(w http.ResponseWriter, r *http.Request)    { s.sendSignal(w, r, true) }

func (s *Server) listSignals(w http.ResponseWriter, r *http.Request) {
	id, ok := pathAgent(w, r)
	if !ok {
		return
	}
	// The engine clamps the page; the min only keeps a huge limit from
	// overflowing the int conversion.
	after, ok1 := queryInt(r, "after")
	limit, ok2 := queryInt(r, "limit")
	if !ok1 || !ok2 {
		writeError(w, http.StatusBadRequest, "after and limit must be non-negative integers")
		return
	}
	list, err := s.eng.SignalsPage(r.Context(), tenantOf(r), id, after, int(min(limit, 1<<20)))
	if err != nil {
		s.fail(w, err)
		return
	}
	out := make([]signalJSON, len(list))
	for i, sg := range list {
		out[i] = signalOf(sg)
	}
	writeJSON(w, http.StatusOK, map[string]any{"signals": out})
}
