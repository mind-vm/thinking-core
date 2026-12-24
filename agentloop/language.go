package agentloop

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
)

// Language lets a run write its scripts in something other than JavaScript
// (ADR-0041). The engine stays the sandbox: an implementation executes the
// script within an execution of it, so that every host call passes the same
// gate, policy, approvals and replay as a call from JavaScript.
//
// As with Channel, only the edges know. A reply is turned into the loop's one
// stored form when it arrives, and the conversation into the language's when
// it leaves; the step log, a Compactor and a resumed run see what they always
// saw. One consequence is visible in a trace: a stored reply fences its
// script as javascript whatever it is written in.
//
// The methods use no type of this package, so that an implementation in
// another module does not have to follow its version.
type Language interface {
	// Name is the language as prose names it, "Python". In lower case it is
	// the tag of a fenced script and the name of the native tool.
	Name() string

	// Protocol is the head of the system prompt: how a reply looks, what
	// carries over to the next script and what the runtime lacks. native is
	// true on ChannelTool. It must name answer(result) as the way to finish.
	Protocol(native bool) string

	// API documents the sandbox's functions in the language. It takes the
	// place of Sandbox.SystemPrompt, whose TypeScript would teach the wrong
	// calls.
	API(sb *sandbox.Sandbox) string

	// Extract returns the script in a reply. It belongs to the language
	// because only its parser can tell a fence that ends the script from one
	// inside a string.
	Extract(reply string) (script string, ok bool)

	// Run executes a script on sb. state is what the last one returned, or
	// what the host set as InitialState, a JSON object; next is what to keep
	// for the following script, in a form only the language needs to know,
	// and is refused above maxState bytes (zero is the sandbox's default,
	// negative no limit).
	//
	// An error is what the model reads, so it says where and what. With one,
	// a non-nil next keeps what the script had done before it. A
	// *sandbox.Suspension and the context's error must come back as they are,
	// with a nil next: that script runs again from its start.
	Run(ctx context.Context, sb *sandbox.Sandbox, script string, state json.RawMessage, maxState int) (logs string, next json.RawMessage, err error)

	// Shape describes what state holds, names and types but no values. Empty
	// when there is nothing to tell.
	Shape(state json.RawMessage) string
}

// scriptTag is the fence tag and tool name of the run's language.
func (l *loop) scriptTag() string {
	if l.cfg.Language == nil {
		return scriptTool
	}
	return strings.ToLower(l.cfg.Language.Name())
}

// say puts one of the loop's own messages into the language's words. The
// JavaScript text stays the source, so that a wording is measured and changed
// in one place; TestLanguageWords fails when a message keeps a word that
// only means something in JavaScript.
//
// Never apply it to what a script printed or a person wrote.
func (l *loop) say(text string) string {
	if l.cfg.Language == nil {
		return text
	}
	return strings.NewReplacer(
		"JavaScript", l.cfg.Language.Name(),
		"javascript", l.scriptTag(),
		"what it kept is in state", "its variables are kept",
		"only what you pass to log() comes back", "only what you print() comes back",
		"console.log what", "print() what",
		"script logs", "script prints",
		"its logs are", "its output is",
		"also logged the output above", "also printed the output above",
		"that logs nothing", "that prints nothing",
		"the script logged nothing", "the script printed nothing",
	).Replace(text)
}

// systemPrompt composes the system prompt for the sandbox of this run.
func (l *loop) systemPrompt(persona string, sb *sandbox.Sandbox) string {
	lang := l.cfg.Language
	if lang == nil {
		return composeSystemPrompt(l.cfg.Protocol, l.cfg.Channel, l.cfg.UserOutput, persona, sb.SystemPrompt())
	}
	protocol := l.cfg.Protocol
	if protocol == "" {
		protocol = lang.Protocol(l.cfg.Channel == ChannelTool)
	}
	return composeSystemPrompt(protocol, l.cfg.Channel, false, persona, lang.API(sb))
}

// tools is what ChannelTool offers.
func (l *loop) tools() []llm.Tool {
	if l.cfg.Language == nil {
		return nativeTools
	}
	t := nativeTools[0]
	t.Name, t.Description = l.scriptTag(), l.say(t.Description)
	return []llm.Tool{t}
}

// readReply finds the script in a text reply. For another language it also
// returns the reply in the stored form.
func (l *loop) readReply(reply string) (text, script string) {
	if l.cfg.Language == nil {
		return reply, ExtractJSBlock(reply)
	}
	script, ok := l.cfg.Language.Extract(reply)
	if script = strings.TrimSpace(script); !ok || script == "" {
		return reply, ""
	}
	// What follows the script is dropped: another block there would not have
	// run, and the model sees from its history that it never happened.
	prose := ""
	if i := strings.Index(reply, script); i >= 0 {
		prose = reply[:max(strings.LastIndex(reply[:i], "\n"), 0)]
		prose = prose[:max(strings.LastIndex(prose, "\n"), 0)]
	}
	return composeReply(prose, script), script
}

// readCalls is fromToolCalls for another language. A sandbox function called
// as if it were a tool is not rewritten: that would need the language's
// syntax, and the model is told instead.
func (l *loop) readCalls(prose string, calls []llm.ToolCall) nativeReply {
	tag := l.scriptTag()
	r := nativeReply{dropped: len(calls) - 1}
	name := strings.ToLower(cleanToolName(calls[0].Name))
	switch args := calls[0].Arguments; {
	case name != tag && name != "code" && name != "script":
		r.problem = fmt.Sprintf("There is no tool %s; call it as a function inside a script. Nothing ran.", cleanToolName(calls[0].Name))
	default:
		var v map[string]any
		if json.Unmarshal([]byte(args), &v) != nil {
			break
		}
		if code, ok := v["code"].(string); ok {
			r.script = strings.TrimSpace(code)
		}
	}
	if r.script == "" {
		if r.problem == "" {
			r.problem = "Your call to " + tag + " carried no script: its arguments must be a JSON object with the script in \"code\". Nothing ran."
		}
		r.text = describeCalls(prose, calls)
		return r
	}
	r.text = composeReply(prose, r.script)
	return r
}

// toLanguage rewrites the fences of the stored form for a text channel. As in
// toToolChannel, a script is an assistant turn answered by an execution
// result; any other javascript block is one that was shown to the user.
func (l *loop) toLanguage(in []llm.Message) []llm.Message {
	if l.cfg.Language == nil {
		return in
	}
	out := append([]llm.Message(nil), in...)
	for i, m := range out {
		if m.Role != "assistant" || i+1 >= len(out) || !isExecutionResult(out[i+1]) {
			continue
		}
		j := strings.Index(m.Content, "```javascript\n")
		if j < 0 {
			continue
		}
		if script := ExtractJSBlock(m.Content); isStaleCodeCopy(script) {
			out[i].Content = "```" + l.scriptTag() + "\n# " + l.say(staleCodeNote) + "\n```"
			continue
		}
		out[i].Content = m.Content[:j+3] + l.scriptTag() + m.Content[j+3+len(scriptTool):]
	}
	return out
}
