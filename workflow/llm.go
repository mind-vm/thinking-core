package workflow

import (
	"context"
	"errors"

	"github.com/mind-vm/thinking-core/llm"
)

// TransientLLMError marks a failed model call as worth another attempt. The
// core writes a terminal error step for any failed call and ends the run;
// the engine must be told which failures are the provider's bad moment and
// which are the run's own, and it cannot read that off an error string.
type TransientLLMError struct{ Err error }

func (e *TransientLLMError) Error() string { return "llm: " + e.Err.Error() }
func (e *TransientLLMError) Unwrap() error { return e.Err }

// ErrBudgetExhausted is what a per-phase client returns, wrapped or not, when
// the agent or its tenant has spent what it may. It pauses the agent: more
// attempts would only spend more.
var ErrBudgetExhausted = errors.New("workflow: budget exhausted")

// llmFor is where the client for one phase of one agent is made: the inner
// client's failures are marked transient, and the budget meter (spend checked
// before each call and recorded after it) goes around that, so a refusal is
// never mistaken for a provider's bad moment. This is why the loop gets a
// client per phase and not one per engine.
func (e *Engine) llmFor(ag Agent, def Definition) llm.Client {
	return e.newMeter(ag, def, transientClient{e.opts.LLM})
}

// transientClient treats every failure of the inner client as transient
// except the ones that are not the provider's: a cancelled context (kill,
// shutdown, timeout, which the engine reads from the context itself) and a
// spent budget. A 400 is retried five times before it fails the agent, which
// is the price of not parsing provider error bodies.
type transientClient struct{ llm.Client }

func (c transientClient) wrap(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil || errors.Is(err, ErrBudgetExhausted) {
		return err
	}
	return &TransientLLMError{Err: err}
}

func (c transientClient) Complete(ctx context.Context, req llm.CompletionRequest) (llm.CompletionResponse, error) {
	r, err := c.Client.Complete(ctx, req)
	return r, c.wrap(ctx, err)
}

func (c transientClient) Stream(ctx context.Context, req llm.CompletionRequest, onChunk func(string)) (llm.CompletionResponse, error) {
	r, err := c.Client.Stream(ctx, req, onChunk)
	return r, c.wrap(ctx, err)
}
