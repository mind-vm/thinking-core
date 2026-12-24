package agentloop

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
)

// Channel is how a script travels from the model to the loop (ADR-0040).
// The model has one tool either way, the sandbox.
//
// Only the edges know the channel. A native call is turned into the reply a
// text model would have written before anything is stored, and the
// conversation is turned into calls and results after everything that shapes
// it (rehydration, compaction, the token budget) is done. So the step log,
// a Compactor and a resumed run see one form, a session can change channel
// between runs, and a result can never lose its call to a trim: pairs are
// made from what is left.
type Channel int

const (
	// ChannelText asks for the script as a ```javascript block in the reply.
	// It works on any chat-completions endpoint.
	ChannelText Channel = iota
	// ChannelTool offers the sandbox as a native tool, javascript({code}).
	// The model and its host have to support tool calling; a host that
	// ignores the tool leaves a model that may still write a block, which
	// runs too.
	ChannelTool
)

const scriptTool = "javascript"

// nativeTools is what ChannelTool offers. A package variable because it must be the
// same bytes in every request, or the provider's cached prefix is lost.
var nativeTools = []llm.Tool{{
	Name:        scriptTool,
	Description: "Run one JavaScript script in the sandbox. Returns what the script logs.",
	Parameters:  json.RawMessage(`{"type":"object","properties":{"code":{"type":"string","description":"The script."}},"required":["code"]}`),
}}

// --- in: a native call becomes a reply ----------------------------------

// nativeReply is a reply with tool calls, in the loop's own form.
type nativeReply struct {
	// text is the reply as a text model would have written it: the prose
	// and the script in a block.
	text   string
	script string
	// adapted is the calls as made when they were not the script tool's,
	// but functions of the sandbox called by name.
	adapted string
	// dropped is how many further calls were not run.
	dropped int
	// problem says why there is no script, for the model to read.
	problem string
}

// fromToolCalls reads the script out of a reply's calls. One script runs per
// turn, so the first call counts and the rest are dropped: they are not
// stored, and the model sees from its history that they never happened.
// Sandbox functions called as if they were tools (readFile twice, say) are
// what a script of those lines does, so a leading group of them is one.
func fromToolCalls(prose string, calls []llm.ToolCall, fns Functions) nativeReply {
	var r nativeReply
	if isScriptTool(calls[0].Name) {
		r.dropped = len(calls) - 1
		r.script = scriptArgument(calls[0].Arguments)
		if r.script == "" {
			r.problem = "Your call to " + scriptTool + " carried no script: its arguments must be a JSON object with the script in \"code\". Nothing ran."
		}
	} else {
		var group []nativeCall
		for _, c := range calls {
			if isScriptTool(c.Name) {
				break
			}
			args, ok := orderedObject(json.RawMessage(c.Arguments))
			if !ok {
				r.problem = fmt.Sprintf("Your call to %s had arguments that are not a JSON object. Nothing ran.", c.Name)
				break
			}
			group = append(group, nativeCall{name: cleanToolName(c.Name), args: args})
		}
		r.dropped = len(calls) - len(group)
		r.adapted = describeCalls(prose, calls)
		if r.problem == "" {
			r.script = render(group, fns)
		}
	}
	if r.problem != "" {
		r.script, r.text = "", describeCalls(prose, calls)
		return r
	}
	r.text = composeReply(prose, r.script)
	return r
}

// cleanToolName drops what gpt-oss leaks into a name from its own format:
// `javascript<|channel|>commentary`.
func cleanToolName(name string) string {
	name, _, _ = strings.Cut(name, "<|")
	return strings.TrimSpace(name)
}

func isScriptTool(name string) bool { return scriptTools[strings.ToLower(cleanToolName(name))] }

// scriptArgument is the script a call carries: "code", else the only string
// there is (a model that names it "script"), else the arguments themselves
// when they are not JSON but compile, which gpt-oss does.
func scriptArgument(args string) string {
	var v map[string]any
	if json.Unmarshal([]byte(args), &v) != nil {
		if code := strings.TrimSpace(args); code != "" && sandbox.ValidateModuleCode("adapted", code) == nil {
			return code
		}
		return ""
	}
	if code, ok := v["code"].(string); ok {
		return strings.TrimSpace(code)
	}
	only, n := "", 0
	for _, x := range v {
		if s, ok := x.(string); ok {
			only, n = s, n+1
		}
	}
	if n != 1 {
		return ""
	}
	return strings.TrimSpace(only)
}

// describeCalls is what the model did, as text, for a trace and for the turn
// a correction answers.
func describeCalls(prose string, calls []llm.ToolCall) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(prose))
	for _, c := range calls {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "(called %s with %s)", c.Name, c.Arguments)
	}
	return b.String()
}

// composeReply writes prose and script as one reply. The first javascript
// block of a reply is its script, so a block the prose brings along goes
// after it.
func composeReply(prose, script string) string {
	block := fenceScript(script)
	prose = strings.TrimSpace(prose)
	switch {
	case prose == "":
		return block
	case strings.Contains(prose, "```"):
		return block + "\n\n" + prose
	}
	return prose + "\n\n" + block
}

// fenceScript wraps a script in a fence no line of it can close. A script
// that arrived as an argument may hold a line of backticks (an example
// in a comment), which a text reply cannot carry.
func fenceScript(script string) string {
	fence := "```"
	for _, line := range strings.Split(script, "\n") {
		line = strings.TrimSpace(line)
		if n := len(line) - len(strings.TrimLeft(line, "`")); n >= len(fence) {
			fence = strings.Repeat("`", n+1)
		}
	}
	return fence + "javascript\n" + script + "\n" + fence
}

// --- out: the conversation becomes calls and results ---------------------

// Stand-ins for a result with nothing in it. An empty tool message says less
// than nothing to a model, which reads it as a broken tool. A program run
// (StepRequest.Script) stores no result at all, only its answer, and a call
// without a result is a request some hosts reject.
const (
	silentResult   = "(the script logged nothing; only what you pass to log() comes back)"
	answeredResult = "(the script ended the task; its answer follows)"
)

// toToolChannel rewrites a conversation in the loop's text form as native
// calls and results. A script is an assistant turn answered by an execution
// result, or one directly followed by another assistant turn, which is how a
// program run reads. Any other text stays text: an earlier answer may
// well show the user a javascript block.
//
// Ids are the message's position. They are stable while the conversation
// only grows, which is while they matter: a trim moves them, and has ended
// the provider's cached prefix already. Nine characters, because that is the
// one length Mistral accepts.
func toToolChannel(in []llm.Message, tool string) []llm.Message {
	out := make([]llm.Message, 0, len(in)+2)
	for i := 0; i < len(in); i++ {
		m := in[i]
		if m.Role != "assistant" || i+1 >= len(in) {
			out = append(out, m)
			continue
		}
		next := in[i+1]
		answered := next.Role == "assistant"
		script, prose, ok := splitScript(m.Content)
		if !ok || (!answered && !isExecutionResult(next)) {
			out = append(out, m)
			continue
		}
		id := fmt.Sprintf("s%08d", i)
		out = append(out, llm.Message{
			Role: "assistant", Content: prose, ThoughtSignatures: m.ThoughtSignatures,
			ToolCalls: []llm.ToolCall{{ID: id, Name: tool, Arguments: codeArguments(script)}},
		})
		result := answeredResult
		if !answered {
			result = strings.TrimPrefix(strings.TrimPrefix(next.Content, executionResultPrefix), "\n")
			if strings.TrimSpace(result) == "" {
				result = silentResult
			}
			i++
		}
		out = append(out, llm.Message{Role: "tool", ToolCallID: id, Content: result})
	}
	return out
}

func codeArguments(script string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	// Escaped, every comparison in every past script would read \u003c.
	enc.SetEscapeHTML(false)
	_ = enc.Encode(struct {
		Code string `json:"code"`
	}{script})
	return strings.TrimSuffix(b.String(), "\n")
}

// splitScript takes a reply apart into its script and everything else.
func splitScript(reply string) (script, rest string, ok bool) {
	lines := strings.Split(reply, "\n")
	for i := 0; i < len(lines); i++ {
		m := fenceOpenRe.FindStringSubmatch(strings.TrimRight(lines[i], "\r"))
		if m == nil {
			continue
		}
		end := -1
		for j := i + 1; j < len(lines); j++ {
			if strings.TrimSpace(lines[j]) == m[1] {
				end = j
				break
			}
		}
		if end < 0 {
			break
		}
		if (m[2] == "javascript" || m[2] == "js") && strings.TrimSpace(m[3]) == "" {
			before := strings.TrimSpace(strings.Join(lines[:i], "\n"))
			after := strings.TrimSpace(strings.Join(lines[end+1:], "\n"))
			return strings.TrimSpace(strings.Join(lines[i+1:end], "\n")), strings.TrimSpace(before + "\n\n" + after), true
		}
		i = end
	}
	return "", reply, false
}

// --- what the model is told ------------------------------------------------

const toolEmissionTemplate = "You solve tasks by writing JavaScript. Call the javascript tool with one script, then stop: it runs in a sandbox, and what it logs comes back to you as the result. Continue like that until {{finish}}.\n\n"

func toolProseCorrection(finish string) string {
	return "Your reply did not call the javascript tool, so nothing ran and nothing was looked at. " +
		"Do not describe what you would do and do not ask for the files: the workspace is already reachable through the Sandbox API. " +
		"Call the javascript tool with your script, and " + finish + "."
}

const toolEmptyCorrection = "Your reply arrived empty: nothing you wrote reached the sandbox. Call the javascript tool with your script."
