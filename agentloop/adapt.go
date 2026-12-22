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
	lines := make([]string, 0, len(ms))
	for _, m := range ms {
		c := nativeCall{name: reply[m[2]:m[3]]}
		if scriptTools[strings.ToLower(c.name)] {
			// The model "called" a tool that runs JavaScript: its body (or
			// its one parameter) is the script it meant.
			code, ok := invokedScript(reply[m[4]:m[5]])
			if !ok {
				return reply, false
			}
			lines = append(lines, code)
			continue
		}
		for _, p := range invokeParamRe.FindAllStringSubmatch(reply[m[4]:m[5]], -1) {
			raw, attrs := p[3], p[2]
			switch {
			case strings.Contains(attrs, `string="true"`):
				c.args = append(c.args, nativeArg{name: p[1], raw: raw})
			default:
				c.args = append(c.args, jsonOrString(p[1], raw))
			}
		}
		lines = append(lines, renderCall(c, fns))
	}
	return rewrite(reply, ms[0][0], ms[len(ms)-1][1], invokeOpenRe, invokeCloseRe, strings.Join(lines, "\n")), true
}

// scriptTools are the tool names a model reaches for when it means "run this
// JavaScript"; there is no such tool here, the script itself is the turn.
var scriptTools = map[string]bool{
	"javascript": true, "js": true, "execute_js": true, "execute_javascript": true,
	"run_javascript": true, "run_js": true, "code": true, "script": true,
}

var strayTagRe = regexp.MustCompile(`</?[^<>]*\bparameter\b[^<>]*>`)

var anyFenceRe = regexp.MustCompile("(?s)```[A-Za-z]*\\s*\n(.*?)\n```")

// invokedScript is the script inside a script tool's invoke: a fenced block,
// else the value of its single parameter, else its bare body. It must compile.
func invokedScript(body string) (string, bool) {
	code := ""
	if m := anyFenceRe.FindStringSubmatch(body); m != nil {
		code = m[1]
	} else if ps := invokeParamRe.FindAllStringSubmatch(body, -1); len(ps) == 1 {
		code = ps[0][3]
	} else if len(ps) == 0 {
		// A bare body; DeepSeek leaves a closing parameter tag in it.
		code = strayTagRe.ReplaceAllString(body, "")
	}
	code = strings.TrimSpace(code)
	if code == "" || sandbox.ValidateModuleCode("adapted", code) != nil {
		return "", false
	}
	return code, true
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

// GLMToolCall reads what GLM puts in <tool_call> tags. That is either its
// template's `name<arg_key>k</arg_key><arg_value>v</arg_value>`, or
// JavaScript in one or several tags: often several opening tags and a single
// closing one, with stray </arg_value> and </think> mixed in, and sometimes
// call syntax with named arguments (`exec(argv: ["ls"])`). A segment that is
// one call is rendered like any adapted call; any other segment is taken as
// written, but only when it compiles and starts with a call, so the tags
// around prose are left alone.
type GLMToolCall struct{}

var (
	glmKVRe    = regexp.MustCompile(`(?s)<arg_key>\s*(.*?)\s*</arg_key>\s*<arg_value>(.*?)</arg_value>`)
	glmTagRe   = regexp.MustCompile(`</?(?:arg_key|arg_value|tool_call|think)>`)
	jsCallStRe = regexp.MustCompile(`^[A-Za-z_$][\w$.]*\s*\(`)
	// `exec argv:["ls"]`: the template's name and one argument, its tags lost.
	glmBareKVRe = regexp.MustCompile(`(?s)^([A-Za-z_$][\w$.]*)\s+([A-Za-z_$][\w$]*)\s*:\s*(.+?)\s*$`)
	namedArgRe  = regexp.MustCompile(`(?s)^\s*([A-Za-z_$][\w$]*)\s*:\s*(.+?)\s*$`)
)

const toolOpen, toolClose = "<tool_call>", "</tool_call>"

// Adapt implements ReplyAdapter.
func (GLMToolCall) Adapt(reply string, fns Functions) (string, bool) {
	first := strings.Index(reply, toolOpen)
	if first < 0 {
		return reply, false
	}
	// A reply may stop before its closing tag (the model ran into its stop
	// token); every segment still has to read as a call, so prose that
	// merely mentions the tag is not taken.
	end := len(reply)
	body := reply[first+len(toolOpen):]
	if last := strings.LastIndex(reply, toolClose); last > first {
		end, body = last+len(toolClose), reply[first+len(toolOpen):last]
	}
	var lines []string
	for _, seg := range strings.Split(body, toolOpen) {
		if name, _, found := strings.Cut(seg, "<arg_key>"); found {
			c := nativeCall{name: strings.TrimSpace(glmTagRe.ReplaceAllString(name, ""))}
			for _, p := range glmKVRe.FindAllStringSubmatch(seg, -1) {
				c.args = append(c.args, jsonOrString(p[1], strings.TrimSpace(p[2])))
			}
			if c.name == "" {
				return reply, false
			}
			lines = append(lines, renderCall(c, fns))
			continue
		}
		js := strings.TrimSpace(glmTagRe.ReplaceAllString(seg, ""))
		if js == "" {
			continue
		}
		line, ok := glmStatement(js, fns)
		if !ok {
			return reply, false
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return reply, false
	}
	return rewrite(reply, first, end, nil, nil, strings.Join(lines, "\n")), true
}

// glmStatement turns one segment into a line of script: a single call is
// rendered (logged, named arguments placed by signature), anything else is
// kept as written. Either way the line must compile.
func glmStatement(js string, fns Functions) (string, bool) {
	if m := glmBareKVRe.FindStringSubmatch(js); m != nil {
		line := renderCall(nativeCall{name: m[1], args: []nativeArg{{name: m[2], raw: m[3], isJSON: true}}}, fns)
		return line, sandbox.ValidateModuleCode("adapted", line) == nil
	}
	if !jsCallStRe.MatchString(js) {
		return "", false
	}
	line := js
	if name, inner, ok := singleCall(js); ok {
		c := nativeCall{name: name}
		named := true
		parts := splitTop(inner)
		for _, part := range parts {
			m := namedArgRe.FindStringSubmatch(part)
			if m == nil {
				named = false
				break
			}
			c.args = append(c.args, nativeArg{name: m[1], raw: m[2], isJSON: true})
		}
		switch {
		case named && len(parts) > 0:
			line = renderCall(c, fns)
		case name == "answer" || name == "log":
			line = name + "(" + inner + ");"
		default:
			line = "log(" + name + "(" + inner + "));"
		}
	}
	if sandbox.ValidateModuleCode("adapted", line) != nil {
		return "", false
	}
	return line, true
}

// singleCall reports whether js is exactly one call, `name(args)` with at most
// trailing semicolons, and returns the name and the text between the
// parentheses.
func singleCall(js string) (name, inner string, ok bool) {
	open := strings.IndexByte(js, '(')
	name = strings.TrimSpace(js[:open])
	closeAt := matchParen(js, open)
	if closeAt < 0 || strings.Trim(js[closeAt+1:], "; \t\n") != "" {
		return "", "", false
	}
	return name, js[open+1 : closeAt], true
}

// matchParen returns the index of the parenthesis closing the one at open,
// skipping string literals, or -1.
func matchParen(s string, open int) int {
	depth := 0
	for i := open; i < len(s); i++ {
		switch c := s[i]; c {
		case '"', '\'', '`':
			i = skipString(s, i)
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
			if depth == 0 {
				if c == ')' {
					return i
				}
				return -1
			}
		}
	}
	return -1
}

// splitTop splits s on the commas that are not inside brackets or strings.
func splitTop(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	depth, start := 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"', '\'', '`':
			i = skipString(s, i)
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	return append(out, s[start:])
}

// skipString returns the index of the quote closing the string literal that
// starts at i, honouring backslash escapes; the end of s if it never closes.
func skipString(s string, i int) int {
	q := s[i]
	for j := i + 1; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case q:
			return j
		}
	}
	return len(s) - 1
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
