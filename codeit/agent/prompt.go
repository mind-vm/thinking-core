package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentloopmem"
	"github.com/mind-vm/thinking-core/codeit/config"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
)

// capture is a model that keeps the first request and answers nothing.
type capture struct{ req *llm.CompletionRequest }

var errCaptured = errors.New("captured")

func (c *capture) Name() string { return "capture" }
func (c *capture) Complete(_ context.Context, req llm.CompletionRequest) (llm.CompletionResponse, error) {
	if c.req == nil {
		c.req = &req
	}
	return llm.CompletionResponse{}, errCaptured
}
func (c *capture) Stream(ctx context.Context, req llm.CompletionRequest, _ func(string)) (llm.CompletionResponse, error) {
	return c.Complete(ctx, req)
}

// Prompt is everything the model is told before the first message: the system
// prompt and, on the tool channel, the tool.
//
// It is taken from the request of a real run whose model only listens, not
// put together again here, so it cannot differ from what is sent. The session
// and its trace see nothing of it, and no provider is called.
func (a *Agent) Prompt(ctx context.Context) (string, error) {
	model := a.Model()
	c := &capture{}
	model.Client = c
	store := struct {
		agentloop.SessionStore
		agentloop.StepStore
		sandbox.GrantStore
	}{agentloopmem.NewSessionStore(nil), agentloopmem.NewStepStore(), sandbox.NewMemoryGrants()}
	silent := func(Msg) {}
	cfg := a.loopConfig(ctx, model, &meter{Client: c, model: model.ID, send: silent}, silent)
	cfg.Sessions, cfg.Steps = store, store
	_, err := agentloop.New(cfg).Run(ctx, agentloop.RunRequest{SessionID: "prompt", Message: "x", Context: a.runContext(model.Model)})
	if c.req == nil {
		return "", fmt.Errorf("no request was made: %w", err)
	}
	var b strings.Builder
	for _, m := range c.req.Messages {
		if m.Role == "system" {
			b.WriteString(m.Content)
			b.WriteString("\n")
		}
	}
	for _, t := range c.req.Tools {
		var schema any
		_ = json.Unmarshal(t.Parameters, &schema)
		p, _ := json.MarshalIndent(schema, "", "  ")
		fmt.Fprintf(&b, "\n## Tool: %s\n\n%s\n\n```json\n%s\n```\n", t.Name, t.Description, p)
	}
	return b.String(), nil
}

// reviewer reads the prompt with the eyes that matter: a developer in the
// script's language who has nothing else to go by, which is what the model is.
const reviewer = `You are an experienced %[1]s developer. Below is everything you are given to work on a code base: no other documentation exists and nobody answers questions. Read it once, as you would the README of an API you have to use today, and say honestly where it makes you stumble.

Look for:
- names or signatures that behave differently from what %[1]s taught you to expect;
- two ways to do one thing, where you would not know which to take;
- statements that contradict each other, or advice that does not fit work on code;
- what you would have to find out by trying: errors, limits, formats, what is allowed;
- functions you would miss, and ones you would never use here;
- order and length: what should come first, what could go.

Answer in Markdown: the five most important findings first, each with the exact quote, what you as a developer would do because of it, and a rewritten version. Then the smaller ones as a list. Then the whole API section as you would have written it, using only functions that are declared. Do not praise. Do not invent functions.

--- the prompt ---

`

// ReviewPrompt has the model r read the session's prompt as a developer.
func (a *Agent) ReviewPrompt(ctx context.Context, r config.Resolved) (string, Tokens, error) {
	p, err := a.Prompt(ctx)
	if err != nil {
		return "", Tokens{}, err
	}
	m := &meter{Client: r.Client, model: r.ID, send: func(Msg) {}}
	resp, err := m.Stream(ctx, llm.CompletionRequest{Model: r.ID, Messages: []llm.Message{{Role: "user", Content: fmt.Sprintf(reviewer, a.languageName()) + p}}}, nil)
	if err == nil && strings.TrimSpace(resp.Content) == "" {
		err = errors.New("the model answered nothing")
	}
	return resp.Content, m.sum(), err
}
