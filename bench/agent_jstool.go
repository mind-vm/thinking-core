package bench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/mind-vm/thinking-core/ext"
	"github.com/mind-vm/thinking-core/sandbox"
)

// JSTool is code-as-action over the provider's native tool channel: the
// sandbox and the script of the code agents, sent as the argument of one
// tool, `javascript`, instead of as a fenced block in prose. It separates two
// things the other agents compare as one: the language the model acts in, and
// the channel the action travels on. Against tool-calling only the language
// differs, against the code agents only the channel.
type JSTool struct {
	Endpoint Endpoint
	// Answer declares answer(): the script itself ends the run, so a result
	// reaches the user without the model reading it and writing it out again
	// in one more turn. Without it the run ends as tool calling does, on a
	// reply that calls nothing. With it such a reply still ends the run.
	Answer bool
}

func (a JSTool) Name() string {
	if a.Answer {
		return "js-tool-answer"
	}
	return "js-tool"
}

const jsToolProtocol = `You solve tasks by calling the javascript tool: its code runs in a sandbox, and what it logs comes back as the result. When you have the result, reply with it and no tool call.

- Each script runs in a fresh scope; only ` + "`state`" + ` carries over.
- log() what you need to read yourself: counts, names, small samples, not whole datasets.
- The runtime is synchronous: no await or Promises, no Node or browser APIs. The functions declared below are all there is.

`

const jsToolCore = `/** Show values to yourself; you read them before writing the next script. */
declare function log(...values: any[]): void;
/** Saved with JSON.stringify for your next script; add fields, it cannot be replaced. */
declare const state: Record<string, any>;
`

func (a JSTool) Run(ctx context.Context, model string, d *Data, task Task) Outcome {
	ctx, cancel := context.WithTimeout(ctx, a.Endpoint.runTimeout())
	defer cancel()

	tools := &mcpFixture{data: d}
	p, err := ext.MCPPack(ctx, "data", tools, ext.MCPConfig{Description: "The company's CRM, billing and product-usage data"})
	if err != nil {
		return Outcome{Err: err}
	}
	sb := sandbox.New(sandbox.RequirePack(), p)
	sb.SetPolicy(sandbox.DefaultPolicy{})
	protocol, core := jsToolProtocol, jsToolCore
	if a.Answer {
		protocol = strings.Replace(protocol, "When you have the result, reply with it and no tool call.", "Continue like that until a script calls answer(result).", 1)
		core = "/** End the task and give result (markdown or JSON) to the user. */\ndeclare function answer(result: string | object): void;\n" + core
	}
	sb.SetCorePrompt(core)

	wire := []wireTool{{Type: "function", Function: wireFunction{
		Name: "javascript", Description: "Run JavaScript in the sandbox. Returns what the script logs.",
		Parameters: map[string]any{
			"type": "object", "required": []string{"code"},
			"properties": map[string]any{"code": map[string]any{"type": "string"}},
		},
	}}}
	msgs := []wireMessage{
		{Role: "system", Content: ptr(Persona + "\n\n" + protocol + sb.SystemPrompt())},
		{Role: "user", Content: ptr(task.Prompt)},
	}
	client := ToolCalling{Endpoint: a.Endpoint}
	var state json.RawMessage
	var out Outcome
	for out.Turns < a.Endpoint.maxTurns() {
		resp, err := client.complete(ctx, wireRequest{Model: model, Messages: msgs, Tools: wire})
		out.Turns++
		if err != nil {
			out.Err = err
			break
		}
		if resp.Usage != nil {
			out.PromptTokens += resp.Usage.PromptTokens
			out.CompletionTokens += resp.Usage.CompletionTokens
		}
		if len(resp.Choices) == 0 {
			out.Err = errors.New("response has no choices")
			break
		}
		msg := resp.Choices[0].Message
		if len(msg.ToolCalls) == 0 {
			if msg.Content != nil {
				out.Final = *msg.Content
			}
			out.ToolCalls = tools.calls()
			return out
		}
		for i := range msg.ToolCalls {
			if msg.ToolCalls[i].Type == "" {
				msg.ToolCalls[i].Type = "function"
			}
		}
		msgs = append(msgs, wireMessage{Role: "assistant", Content: msg.Content, ToolCalls: msg.ToolCalls})
		for _, call := range msg.ToolCalls {
			var args struct {
				Code string `json:"code"`
			}
			var result string
			switch err := json.Unmarshal([]byte(call.Function.Arguments), &args); {
			case call.Function.Name != "javascript":
				result = fmt.Sprintf("Error: there is no tool %q; call its function inside the javascript tool's code", call.Function.Name)
			case err != nil:
				result = "Error: the arguments are not a JSON object: " + err.Error()
			default:
				logs, ret, err := sb.ExecuteTurnContext(ctx, args.Code, state)
				if ret != nil {
					state = ret
				}
				if v, ok := sb.TakeAnswer(); a.Answer && ok && err == nil {
					out.Final, out.ToolCalls = v, tools.calls()
					return out
				}
				result = logs
				if err != nil {
					result += "\nError: " + err.Error()
				}
				if strings.TrimSpace(result) == "" {
					result = "(the script logged nothing)"
				}
			}
			msgs = append(msgs, wireMessage{Role: "tool", ToolCallID: call.ID, Content: ptr(result)})
		}
	}
	out.ToolCalls = tools.calls()
	if out.Err == nil {
		out.Err = fmt.Errorf("no final answer within %d turns", a.Endpoint.maxTurns())
	}
	return out
}
