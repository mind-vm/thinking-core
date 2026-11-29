package bench

import (
	"context"
	"fmt"

	"github.com/mind-vm/thinking-core/bench/reliability"
	"github.com/mind-vm/thinking-core/ext"
	"github.com/mind-vm/thinking-core/sandbox"
)

// CodeBare is a code-as-action agent without the agentloop around it: the
// driver of bench/reliability over this bench's tools, reached the same
// way as thinking-core reaches them (require('mcp/data') through
// ext.MCPPack), with the same persona and turn cap. Arm picks how data
// carries between scripts:
//
//   - "script": nothing carries; only what a script logged is in the
//     conversation (bench/reliability's arm A).
//   - "state": the global state carries and its shape is shown — the
//     library's protocol without the library (arm C). It is the control:
//     against thinking-core it measures what the loop adds, against the
//     other two what the carry does.
//   - "data": a global data object carries and its values are shown each
//     turn, as the first thinking-core did (arm D). Where the results are
//     large, this is where it should part from state.
//
// The thinking-core and tool-calling agents are unchanged by it.
type CodeBare struct {
	Endpoint Endpoint
	Arm      string // "script", "state" or "data"
}

var bareArms = map[string]string{
	"script": reliability.ArmScript,
	"state":  reliability.ArmState,
	"data":   reliability.ArmData,
}

// BareAgents names the CodeBare agents the CLI accepts.
var BareAgents = []string{"script", "state", "data"}

func (a CodeBare) Name() string { return a.Arm }

func (a CodeBare) Run(ctx context.Context, model string, d *Data, task Task) Outcome {
	arm, ok := bareArms[a.Arm]
	if !ok {
		return Outcome{Err: fmt.Errorf("unknown arm %q", a.Arm)}
	}
	ctx, cancel := context.WithTimeout(ctx, a.Endpoint.runTimeout())
	defer cancel()

	tools := &mcpFixture{data: d}
	p, err := ext.MCPPack(ctx, "data", tools, ext.MCPConfig{Description: "The company's CRM, billing and product-usage data"})
	if err != nil {
		return Outcome{Err: err}
	}
	sb := sandbox.New(sandbox.RequirePack(ctx), p)
	// The policy thinking-core states too: it allows the read-only tools.
	sb.SetPolicy(sandbox.DefaultPolicy{})

	chat := &reliability.Chat{BaseURL: a.Endpoint.BaseURL, APIKey: a.Endpoint.APIKey, HTTP: a.Endpoint.HTTPClient}
	run := reliability.DriveCode(ctx, chat, reliability.Model{Name: model, ID: model}, arm, sb, Persona, []string{task.Prompt}, a.Endpoint.maxTurns())

	out := Outcome{Turns: run.Turns, PromptTokens: run.PromptTokens, CompletionTokens: run.CompletionTokens, ToolCalls: tools.calls()}
	if len(run.Answers) > 0 {
		out.Final = run.Answers[0]
	}
	switch {
	case run.Err != nil:
		out.Err = run.Err
	case run.Status != "answered":
		out.Err = fmt.Errorf("run ended with status %q", run.Status)
	}
	return out
}
