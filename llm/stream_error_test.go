package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// Some gateways (Melious, LiteLLM, OpenRouter) answer a refused request
// with HTTP 200 and an error frame inside the stream. Read as a delta-less
// chunk it became an empty turn, which the loop retried and then reported
// as "model returned an empty response" — the one message that hid the
// actual cause (an exhausted balance) from the person who could fix it.
func TestStreamSurfacesAnErrorFrame(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"type":"error","error":{"message":"Insufficient credits for request","type":"billing_error","code":"insufficient_quota"}}`+"\n\n")
	}))
	defer srv.Close()

	var chunks []string
	_, err := testClient(t, srv, 0).Stream(context.Background(), CompletionRequest{
		Messages: []Message{{Role: "user", Content: "hi"}},
	}, func(c string) { chunks = append(chunks, c) })
	if err == nil {
		t.Fatal("Stream: want an error for an in-stream error frame, got nil")
	}
	var se *StreamError
	if !errors.As(err, &se) {
		t.Fatalf("error = %T %v, want *StreamError", err, err)
	}
	if se.Code != any("insufficient_quota") || !strings.Contains(err.Error(), "Insufficient credits") {
		t.Fatalf("error = %v, want the upstream's code and message", err)
	}
	if len(chunks) != 0 {
		t.Fatalf("chunks = %q, want none", chunks)
	}
	// A refusal is an answer, not a dropped stream: falling back to
	// Complete would spend a second request on the same refusal.
	if got := calls.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1", got)
	}
}
