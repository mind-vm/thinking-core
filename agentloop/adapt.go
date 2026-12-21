package agentloop

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/mind-vm/thinking-core/sandbox"
)

// ReplyAdapter rewrites a reply written in a model's native tool-call markup
// into a reply carrying one ```javascript block, before the loop looks for a
// script in it.
//
// It exists because a correction is not enough. Open models fall back to the
// tool-call syntax they were trained on, and some repeat it after being told
// in so many words that nothing ran: deepseek-v4.1-flash-1214 solved 0 of 9
// small coding tasks with the named correction and 9 of 9 with its replies
// rewritten (Melious, 2026-12-21). The call the model meant is unambiguous,
// so running it is the runtime matching the model's intent rather than a new
// rule in the prompt.
//
// The rewritten reply is what the run stores and what later prompts replay,
// so the model sees its own turn as a script; the original is kept in the
// step's ToolArgs ("adapted_from") and never reaches a prompt. The calls a
// rewritten script makes go through the gate like any other.
type ReplyAdapter interface {
	// Adapt returns the rewritten reply and true when reply is markup this
	// adapter recognises. fns are the sandbox's functions with their
	// parameter names, to turn named arguments into positional ones.
	Adapt(reply string, fns Functions) (string, bool)
}

// Functions maps each function a sandbox declares to its parameter names, in
// declaration order. A function without parameters maps to an empty slice.
type Functions map[string][]string

// Adapters tries each adapter in order and returns the first rewrite.
type Adapters []ReplyAdapter

// Adapt implements ReplyAdapter.
func (as Adapters) Adapt(reply string, fns Functions) (string, bool) {
	for _, a := range as {
		if out, ok := a.Adapt(reply, fns); ok {
			return out, true
		}
	}
	return reply, false
}

// NativeToolCalls knows every family this package has an adapter for. The
// formats do not overlap, so one list serves every model and no host has to
// map model names (which gateways rename) to families. A host that wants
// exactly one family names that adapter instead.
var NativeToolCalls ReplyAdapter = Adapters{InvokeCalls{}, KimiToolCall{}, QwenXML{}, HermesJSON{}, GLMToolCall{}}

// --- the families -----------------------------------------------------

// InvokeCalls reads invoke-element markup: DeepSeek's DSML
// (`<｜DSML｜ invoke name="exec"><｜DSML｜ parameter name="argv" string="false">`)
// and `<function_calls><invoke name="…"><parameter name="…">`. A parameter
// marked string="true" is a string; otherwise a value that parses as JSON is
// taken as JSON.
type InvokeCalls struct{}

var (
	invokeRe      = regexp.MustCompile(`(?s)<[^<>]*\binvoke\s+name="([A-Za-z_$][\w$.]*)"[^<>]*>(.*?)</[^<>]*\binvoke\s*>`)
	invokeParamRe = regexp.MustCompile(`(?s)<[^<>]*\bparameter\s+name="([A-Za-z_$][\w$]*)"([^<>]*)>(.*?)</[^<>]*\bparameter\s*>`)
	invokeOpenRe  = regexp.MustCompile(`(?s)<[^<>/]*calls\s*>\s*$`)
	invokeCloseRe = regexp.MustCompile(`(?s)^\s*</[^<>]*calls\s*>`)
)

// Adapt implements ReplyAdapter.
func (InvokeCalls) Adapt(reply string, fns Functions) (string, bool) {
	ms := invokeRe.FindAllStringSubmatchIndex(reply, -1)
	if len(ms) == 0 {
		return reply, false
	}
	calls := make([]nativeCall, 0, len(ms))
	for _, m := range ms {
		c := nativeCall{name: reply[m[2]:m[3]]}
		for _, p := range invokeParamRe.FindAllStringSubmatch(reply[m[4]:m[5]], -1) {
			raw, attrs := p[3], p[2]
			switch {
			case strings.Contains(attrs, `string="true"`):
				c.args = append(c.args, nativeArg{name: p[1], raw: raw})
			default:
				c.args = append(c.args, jsonOrString(p[1], raw))
			}
		}
		calls = append(calls, c)
	}
	return rewrite(reply, ms[0][0], ms[len(ms)-1][1], invokeOpenRe, invokeCloseRe, render(calls, fns)), true
}

// QwenXML reads `<function=name><parameter=p>value</parameter></function>`,
// the format of Qwen's coder models, usually inside <tool_call>.
type QwenXML struct{}

var (
	qwenFuncRe  = regexp.MustCompile(`(?s)<function=([A-Za-z_$][\w$.]*)>(.*?)</function>`)
	qwenParamRe = regexp.MustCompile(`(?s)<parameter=([A-Za-z_$][\w$]*)>(.*?)</parameter>`)
	toolOpenRe  = regexp.MustCompile(`(?s)<tool_call>\s*$`)
	toolCloseRe = regexp.MustCompile(`(?s)^\s*</tool_call>`)
)

// Adapt implements ReplyAdapter.
func (QwenXML) Adapt(reply string, fns Functions) (string, bool) {
	ms := qwenFuncRe.FindAllStringSubmatchIndex(reply, -1)
	if len(ms) == 0 {
		return reply, false
	}
	calls := make([]nativeCall, 0, len(ms))
	for _, m := range ms {
		c := nativeCall{name: reply[m[2]:m[3]]}
		for _, p := range qwenParamRe.FindAllStringSubmatch(reply[m[4]:m[5]], -1) {
			// The format puts each value on lines of its own; exactly those
			// newlines go, since the rest may be indentation an edit needs.
			v := strings.TrimSuffix(strings.TrimPrefix(p[2], "\n"), "\n")
			c.args = append(c.args, jsonOrString(p[1], v))
		}
		calls = append(calls, c)
	}
	return rewrite(reply, ms[0][0], ms[len(ms)-1][1], toolOpenRe, toolCloseRe, render(calls, fns)), true
}

// HermesJSON reads `<tool_call>{"name": …, "arguments": {…}}</tool_call>`,
// the Hermes/Qwen chat-template format; arguments may also arrive as a
// JSON-encoded string. Bare JSON without the tags is not adapted: an answer
// may well be JSON.
type HermesJSON struct{}

var toolCallRe2 = regexp.MustCompile(`(?s)<tool_call>(.*?)</tool_call>`)

// Adapt implements ReplyAdapter.
func (HermesJSON) Adapt(reply string, fns Functions) (string, bool) {
	ms := toolCallRe2.FindAllStringSubmatchIndex(reply, -1)
	if len(ms) == 0 {
		return reply, false
	}
	calls := make([]nativeCall, 0, len(ms))
	for _, m := range ms {
		var v struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		body := strings.TrimSpace(reply[m[2]:m[3]])
		if json.Unmarshal([]byte(body), &v) != nil || v.Name == "" {
			return reply, false
		}
		args := v.Arguments
		var encoded string
		if json.Unmarshal(args, &encoded) == nil {
			args = json.RawMessage(encoded)
		}
		fields, ok := orderedObject(args)
		if !ok {
			return reply, false
		}
		calls = append(calls, nativeCall{name: v.Name, args: fields})
	}
	return rewrite(reply, ms[0][0], ms[len(ms)-1][1], nil, nil, render(calls, fns)), true
}

// GLMToolCall reads GLM's `<tool_call>name<arg_key>k</arg_key><arg_value>v</arg_value></tool_call>`,
// and the variant GLM falls into inside the same tags: plain JavaScript, often
// with a stray </arg_value> left in. That variant is taken as the script only
// when it compiles and starts with a call, so a tag around prose is left alone.
type GLMToolCall struct{}

var (
	glmKVRe    = regexp.MustCompile(`(?s)<arg_key>\s*(.*?)\s*</arg_key>\s*<arg_value>(.*?)</arg_value>`)
	glmTagRe   = regexp.MustCompile(`</?arg_(?:key|value)>`)
	jsCallStRe = regexp.MustCompile(`^[A-Za-z_$][\w$.]*\s*\(`)
)

// Adapt implements ReplyAdapter.
func (GLMToolCall) Adapt(reply string, fns Functions) (string, bool) {
	ms := toolCallRe2.FindAllStringSubmatchIndex(reply, -1)
	if len(ms) == 0 {
		return reply, false
	}
	var lines []string
	for _, m := range ms {
		body := reply[m[2]:m[3]]
		if name, _, found := strings.Cut(body, "<arg_key>"); found {
			c := nativeCall{name: strings.TrimSpace(name)}
			for _, p := range glmKVRe.FindAllStringSubmatch(body, -1) {
				c.args = append(c.args, jsonOrString(p[1], strings.TrimSpace(p[2])))
			}
			if c.name == "" {
				return reply, false
			}
			lines = append(lines, renderCall(c, fns))
			continue
		}
		js := strings.TrimSpace(glmTagRe.ReplaceAllString(body, ""))
		if !jsCallStRe.MatchString(js) || sandbox.ValidateModuleCode("adapted", js) != nil {
			return reply, false
		}
		lines = append(lines, js)
	}
	return rewrite(reply, ms[0][0], ms[len(ms)-1][1], nil, nil, strings.Join(lines, "\n")), true
}

// KimiToolCall reads Kimi's section markup:
// `<|tool_call_begin|>functions.name:0<|tool_call_argument_begin|>{…}<|tool_call_end|>`.
type KimiToolCall struct{}

var (
	kimiCallRe  = regexp.MustCompile(`(?s)<\|tool_call_begin\|>\s*(?:functions\.)?([A-Za-z_$][\w$.]*?)(?::\d+)?\s*<\|tool_call_argument_begin\|>(.*?)<\|tool_call_end\|>`)
	kimiOpenRe  = regexp.MustCompile(`(?s)<\|tool_calls_section_begin\|>\s*$`)
	kimiCloseRe = regexp.MustCompile(`(?s)^\s*<\|tool_calls_section_end\|>`)
)

// Adapt implements ReplyAdapter.
func (KimiToolCall) Adapt(reply string, fns Functions) (string, bool) {
	ms := kimiCallRe.FindAllStringSubmatchIndex(reply, -1)
	if len(ms) == 0 {
		return reply, false
	}
	calls := make([]nativeCall, 0, len(ms))
	for _, m := range ms {
		fields, ok := orderedObject(json.RawMessage(strings.TrimSpace(reply[m[4]:m[5]])))
		if !ok {
			return reply, false
		}
		calls = append(calls, nativeCall{name: reply[m[2]:m[3]], args: fields})
	}
	return rewrite(reply, ms[0][0], ms[len(ms)-1][1], kimiOpenRe, kimiCloseRe, render(calls, fns)), true
}

// --- rendering ----------------------------------------------------------

type nativeCall struct {
	name string
	args []nativeArg
}

// nativeArg is one named argument. raw is a JS literal when isJSON (JSON is
// valid JavaScript), otherwise the string it holds.
type nativeArg struct {
	name   string
	raw    string
	isJSON bool
}

func (a nativeArg) literal() string {
	if a.isJSON {
		return a.raw
	}
	b, _ := json.Marshal(a.raw)
	return string(b)
}

func jsonOrString(name, raw string) nativeArg {
	if t := strings.TrimSpace(raw); t != "" && json.Valid([]byte(t)) {
		return nativeArg{name: name, raw: t, isJSON: true}
	}
	return nativeArg{name: name, raw: raw}
}

// orderedObject reads a JSON object's members in the order they were
// written: the order a model listed arguments in is the best guess at their
// positions, and a map would lose it.
func orderedObject(raw json.RawMessage) ([]nativeArg, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return []nativeArg{}, true
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	out := []nativeArg{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, _ := t.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, false
		}
		out = append(out, nativeArg{name: key, raw: string(v), isJSON: true})
	}
	return out, true
}

func render(calls []nativeCall, fns Functions) string {
	lines := make([]string, 0, len(calls))
	for _, c := range calls {
		lines = append(lines, renderCall(c, fns))
	}
	return strings.Join(lines, "\n")
}

// renderCall writes one call as a statement. Its result is logged, because
// the model made the call to see it; answer and log are called as they are.
//
// Arguments are placed by the declared signature: by name first; then the
// unmatched ones fill the open non-option parameters in order (a model that
// says old_string/new_string means find/replace); whatever is left becomes
// the option object. A function the sandbox does not declare gets its
// arguments as one object, and the script's ReferenceError tells the model
// what exists.
func renderCall(c nativeCall, fns Functions) string {
	params, known := fns[c.name]
	var args []string
	switch {
	case !known && len(c.args) == 1:
		args = []string{c.args[0].literal()}
	case !known:
		if len(c.args) > 0 {
			args = []string{object(c.args)}
		}
	default:
		args = place(params, c.args)
	}
	call := fmt.Sprintf("%s(%s)", c.name, strings.Join(args, ", "))
	if c.name == "answer" || c.name == "log" {
		return call + ";"
	}
	return "log(" + call + ");"
}

func place(params []string, given []nativeArg) []string {
	slots := make([]string, len(params))
	used := make([]bool, len(given))
	for i, p := range params {
		for j, a := range given {
			if !used[j] && a.name == p {
				slots[i], used[j] = a.literal(), true
				break
			}
		}
	}
	var pending []nativeArg
	for j, a := range given {
		if !used[j] {
			pending = append(pending, a)
		}
	}
	optsAt := -1
	for i, p := range params {
		if slots[i] != "" {
			continue
		}
		if isOptions(p) {
			if optsAt < 0 {
				optsAt = i
			}
			continue
		}
		if len(pending) > 0 {
			slots[i], pending = pending[0].literal(), pending[1:]
		}
	}
	if len(pending) > 0 {
		if optsAt >= 0 {
			slots[optsAt] = object(pending)
		} else {
			slots = append(slots, object(pending))
		}
	}
	for i := range slots {
		if slots[i] == "" {
			slots[i] = "undefined"
		}
	}
	for len(slots) > 0 && slots[len(slots)-1] == "undefined" {
		slots = slots[:len(slots)-1]
	}
	return slots
}

func isOptions(p string) bool {
	l := strings.ToLower(p)
	return strings.HasSuffix(l, "opts") || strings.HasSuffix(l, "options")
}

func object(args []nativeArg) string {
	parts := make([]string, len(args))
	for i, a := range args {
		k, _ := json.Marshal(a.name)
		parts[i] = string(k) + ": " + a.literal()
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// rewrite replaces reply[start:end] (widened to an enclosing wrapper tag, when
// one sits directly around it) with a script block, keeping the prose before
// and after it.
func rewrite(reply string, start, end int, open, close *regexp.Regexp, script string) string {
	if open != nil {
		if m := open.FindStringIndex(reply[:start]); m != nil {
			start = m[0]
		}
	}
	if close != nil {
		if m := close.FindStringIndex(reply[end:]); m != nil {
			end += m[1]
		}
	}
	parts := []string{}
	if before := strings.TrimSpace(reply[:start]); before != "" {
		parts = append(parts, before)
	}
	parts = append(parts, "```javascript\n"+script+"\n```")
	if after := strings.TrimSpace(reply[end:]); after != "" {
		parts = append(parts, after)
	}
	return strings.Join(parts, "\n\n")
}

// --- reading the sandbox's declarations ------------------------------------

var declareFnRe = regexp.MustCompile(`declare\s+function\s+([A-Za-z_$][\w$]*)\s*(?:<[^>()]*>)?\s*\(`)

// FunctionsFromPrompt reads the parameter names of every `declare function`
// in a sandbox's system prompt — the packs' TypeScript declarations, which are
// the model's whole interface and so the names it uses for arguments.
// Namespaced members (`declare const browser: {…}`) are not listed; a call to
// one is rendered with an object argument.
func FunctionsFromPrompt(prompt string) Functions {
	out := Functions{}
	for _, m := range declareFnRe.FindAllStringSubmatchIndex(prompt, -1) {
		name := prompt[m[2]:m[3]]
		if _, seen := out[name]; seen {
			continue
		}
		params, ok := paramList(prompt[m[1]:])
		if !ok {
			continue
		}
		out[name] = params
	}
	return out
}

// paramList reads the parameter names from s, which starts just after a
// declaration's "(", up to the matching ")". Brackets are balanced, `//` and
// `/* */` comments skipped (the exec declaration comments its options), and
// commas split parameters only at the top level.
func paramList(s string) ([]string, bool) {
	var segs []string
	depth, start := 0, 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '/' && i+1 < len(s) && s[i+1] == '/':
			if nl := strings.IndexByte(s[i:], '\n'); nl >= 0 {
				i += nl
			} else {
				return nil, false
			}
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			if e := strings.Index(s[i+2:], "*/"); e >= 0 {
				i += e + 3
			} else {
				return nil, false
			}
		case c == '(' || c == '[' || c == '{' || c == '<':
			depth++
		case c == '>' && i > 0 && s[i-1] == '=':
			// the arrow of a function type, not a closing angle bracket
		case c == ']' || c == '}' || c == '>':
			depth--
		case c == ')':
			if depth == 0 {
				segs = append(segs, s[start:i])
				return paramNames(segs), true
			}
			depth--
		case c == ',' && depth == 0:
			segs = append(segs, s[start:i])
			start = i + 1
		}
	}
	return nil, false
}

var identRe = regexp.MustCompile(`^[A-Za-z_$][\w$]*`)

func paramNames(segs []string) []string {
	names := []string{}
	for _, seg := range segs {
		seg = strings.TrimPrefix(strings.TrimSpace(seg), "...")
		if n := identRe.FindString(seg); n != "" {
			names = append(names, n)
		}
	}
	return names
}
