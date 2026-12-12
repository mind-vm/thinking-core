package scenario

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/mind-vm/thinking-core/llm"
)

// ErrOutOfReplies is what a ScriptedLLM returns once its replies are spent. A
// loop that asks one more time than the scenario planned fails loudly; a
// repeat of the last reply would loop until some limit and hide the cause.
var ErrOutOfReplies = errors.New("scenario: the scripted model has no more replies")

// ScriptedLLM answers each completion with the next scenario reply, in order
// across every turn of the run. It spends no tokens, so a report's model cost
// is a true zero, not an estimate.
type ScriptedLLM struct {
	mu      sync.Mutex
	replies []LLMReply
	next    int
}

var _ llm.Client = (*ScriptedLLM)(nil)

// NewScriptedLLM returns a client that plays replies. It copies the slice.
func NewScriptedLLM(replies []LLMReply) *ScriptedLLM {
	return &ScriptedLLM{replies: append([]LLMReply(nil), replies...)}
}

func (l *ScriptedLLM) Name() string { return "scripted" }

// Calls is how many replies have been served, for the report's model count.
func (l *ScriptedLLM) Calls() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.next
}

func (l *ScriptedLLM) Complete(ctx context.Context, _ llm.CompletionRequest) (llm.CompletionResponse, error) {
	if err := ctx.Err(); err != nil {
		return llm.CompletionResponse{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.next >= len(l.replies) {
		return llm.CompletionResponse{}, ErrOutOfReplies
	}
	r := l.replies[l.next]
	l.next++
	content := r.Text
	if r.Script != "" {
		// The loop reads code out of a fenced block, as a real model writes it.
		content = "```javascript\n" + r.Script + "\n```"
	}
	return llm.CompletionResponse{Content: content, Model: "scripted", FinishReason: "stop"}, nil
}

// Stream delivers the whole reply as one chunk: there is no incremental
// output to imitate, and one chunk keeps the callback's contract.
func (l *ScriptedLLM) Stream(ctx context.Context, req llm.CompletionRequest, onChunk func(string)) (llm.CompletionResponse, error) {
	resp, err := l.Complete(ctx, req)
	if err != nil {
		return resp, err
	}
	if onChunk != nil {
		onChunk(resp.Content)
	}
	return resp, nil
}

// Clock is a run's virtual time. It starts where the scenario says and moves
// only when the driver advances it (a sleep, an expired approval), so two runs
// of one scenario see the same instants whatever the machine's clock says.
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

func NewClock(start time.Time) *Clock { return &Clock{now: start.UTC()} }

func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Set puts the clock at t. It exists for one caller, the simulation of a wait
// for several agents: they start together and each takes as long as its own
// sleeps, so the clock goes back to the start for the next one and on to the
// instant the wait is decided. Nothing else may rewind it.
func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	c.now = t.UTC()
	c.mu.Unlock()
}

// Advance moves the clock forward by d. A zero or negative d is ignored:
// time running backwards would let a deadline that passed become pending
// again, and a driver computing a negative wait has a bug the report should
// not paper over by rewinding.
func (c *Clock) Advance(d time.Duration) {
	if d <= 0 {
		return
	}
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}
