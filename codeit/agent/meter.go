package agent

import (
	"context"
	"sync"
	"time"

	"github.com/mind-vm/thinking-core/llm"
)

// meter counts what every model call costs, the ones a script makes with
// ai() too: the loop's own total has no cached tokens and misses those.
type meter struct {
	llm.Client
	model string
	send  func(Msg)
	spend spending

	mu    sync.Mutex
	total Tokens
}

func (m *meter) Complete(ctx context.Context, req llm.CompletionRequest) (llm.CompletionResponse, error) {
	if err := m.allow(); err != nil {
		return llm.CompletionResponse{}, err
	}
	start := time.Now()
	r, err := m.Client.Complete(ctx, req)
	m.count(r, err, start)
	return r, err
}

func (m *meter) Stream(ctx context.Context, req llm.CompletionRequest, onChunk func(string)) (llm.CompletionResponse, error) {
	if err := m.allow(); err != nil {
		return llm.CompletionResponse{}, err
	}
	start := time.Now()
	r, err := m.Client.Stream(ctx, req, onChunk)
	m.count(r, err, start)
	return r, err
}

func (m *meter) allow() error {
	t := m.sum()
	return m.spend.allow(t.In + t.Out)
}

func (m *meter) count(r llm.CompletionResponse, err error, start time.Time) {
	if err != nil {
		return
	}
	t := Tokens{Calls: 1, In: r.InputTokens, Cached: r.CachedTokens, Out: r.OutputTokens, Reasoning: r.ReasoningTokens}
	m.mu.Lock()
	m.total.add(t)
	m.mu.Unlock()
	m.send(Usage{Model: m.model, Tokens: t, Latency: time.Since(start)})
}

func (m *meter) sum() Tokens {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.total
}
