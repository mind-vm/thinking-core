// Package fakellm is an OpenAI-wire endpoint that answers each completion
// with the next canned reply, so tests drive the whole agent loop with no
// API key and no network.
package fakellm

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

const (
	// Fail is a reply that answers with HTTP 500: a provider having a bad
	// moment, for tests of what the engine does about one.
	Fail = "\x00fakellm:fail"
	// Hang is a reply that never arrives: the request is held open until the
	// caller gives up, for tests that cancel a phase in flight.
	Hang = "\x00fakellm:hang"
)

// Server is the scripted endpoint. Point llm.Config.BaseURL at URL.
type Server struct {
	URL string

	mu      sync.Mutex
	replies []string
	bodies  [][]byte
	hung    int // requests held by Hang that ended because the caller left

	// byModel, when set, replaces replies: each request is answered from the
	// list of the model it names, in that model's own order. used counts how
	// many of each list were handed out.
	byModel map[string][]string
	used    map[string]int
}

// NewByModel starts a server that answers by the model a request names, so
// that several agents in one test (a workflow's children) each get their own
// script however their phases interleave. A request for a model with no list,
// or past the end of its list, is a 500 for the same reason New's is.
func NewByModel(t testing.TB, replies map[string][]string) *Server {
	t.Helper()
	s := &Server{byModel: replies, used: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	return s
}

// New starts a server that returns replies in order and fails every request
// after them with a 500: a loop that asks once too often is a test failure,
// and a silent repeat of the last reply would hide it.
func New(t testing.TB, replies ...string) *Server {
	t.Helper()
	s := &Server{replies: replies}
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	return s
}

// Script fences code the way the model is expected to answer: the engine
// only runs JavaScript it finds in a ```javascript block.
func Script(code string) string { return "```javascript\n" + code + "\n```" }

// Requests returns the raw JSON body of every completion request so far, in
// arrival order, for asserting on what the model was shown.
func (s *Server) Requests() [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]byte(nil), s.bodies...)
}

// Abandoned counts the Hang requests whose caller gave up, which is how a
// test sees that a cancelled phase really cut its model call off.
func (s *Server) Abandoned() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hung
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	i := len(s.bodies)
	s.bodies = append(s.bodies, body)
	replies := s.replies
	if s.byModel != nil {
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &req)
		replies = s.byModel[req.Model]
		i = s.used[req.Model]
		s.used[req.Model]++
	}
	s.mu.Unlock()
	if i >= len(replies) {
		http.Error(w, fmt.Sprintf("fakellm: request %d but the script has %d replies", i+1, len(replies)), http.StatusInternalServerError)
		return
	}
	switch replies[i] {
	case Fail:
		http.Error(w, "fakellm: scripted failure", http.StatusInternalServerError)
		return
	case Hang:
		<-r.Context().Done()
		s.mu.Lock()
		s.hung++
		s.mu.Unlock()
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	chunk, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": replies[i]}}}})
	stop, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": "stop"}}})
	fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", chunk, stop)
}
