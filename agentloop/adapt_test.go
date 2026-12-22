package agentloop_test

import (
	"reflect"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
)

// workspaceFns are the signatures the workspace and exec packs declare,
// as FunctionsFromPrompt reads them.
var workspaceFns = agentloop.Functions{
	"readFile":  {"path", "opts"},
	"writeFile": {"path", "content"},
	"editFile":  {"path", "find", "replace", "opts"},
	"glob":      {"pattern"},
	"listDir":   {"path"},
	"exec":      {"argv", "opts"},
}

func TestFunctionsFromPrompt(t *testing.T) {
	prompt := `// --- Workspace ---
/** Read a text file. */
declare function readFile(path: string, opts?: { offset?: number; limit?: number }): string;
declare function editFile(path: string, find: string, replace: string, opts?: { all?: boolean }): number;
declare function listDir(path?: string): Array<{ name: string; dir: boolean }>;
declare function exec(argv: string[], opts?: {
    cwd?: string;        // relative to the project root
    timeoutMs?: number;  // default 30000
}): { stdout: string; code: number };
declare function answer(result: any): void;
declare function log(...args: any[]): void;
declare function now(): string;
declare const browser: { goto(url: string): void };`
	want := agentloop.Functions{
		"readFile": {"path", "opts"},
		"editFile": {"path", "find", "replace", "opts"},
		"listDir":  {"path"},
		"exec":     {"argv", "opts"},
		"answer":   {"result"},
		"log":      {"args"},
		"now":      {},
	}
	if got := agentloop.FunctionsFromPrompt(prompt); !reflect.DeepEqual(got, want) {
		t.Errorf("FunctionsFromPrompt =\n %v\nwant\n %v", got, want)
	}
}

// Each family's markup as the model sends it, and the script it becomes.
// Literal expectations: the mapping from named parameters to positions is
// the part a refactor would silently get wrong.
func TestNativeToolCalls(t *testing.T) {
	cases := []struct{ name, reply, want string }{
		{"deepseek dsml",
			"<｜DSML｜ calls>\n<｜DSML｜ invoke name=\"exec\">\n<｜DSML｜ parameter name=\"argv\" string=\"false\">[\"ls\", \"-la\"]</｜DSML｜ parameter>\n</｜DSML｜ invoke>\n</｜DSML｜ calls>",
			"```javascript\nlog(exec([\"ls\", \"-la\"]));\n```"},
		// deepseek-v4.1-flash-1214 via the CLI: it "calls" a tool named
		// javascript and puts the script in a fence inside the invoke.
		{"dsml invoke of a javascript tool runs its code",
			"\n\n<｜DSML｜ calls>\n<｜DSML｜ invoke name=\"javascript\">\n```\nlog(readFile(\"go.mod\"));\nlog(readFile(\"rpn.go\"));\n```\n</｜DSML｜ invoke>\n</｜DSML｜ calls>",
			"```javascript\nlog(readFile(\"go.mod\"));\nlog(readFile(\"rpn.go\"));\n```"},
		{"dsml javascript tool with a stray closing parameter tag",
			"<｜DSML｜ calls>\n<｜DSML｜ invoke name=\"javascript\">\nlog(glob(\"**/*\"));\nlog(readFile(\"slug.go\"));\n</｜DSML｜ parameter>\n</｜DSML｜ invoke>\n</｜DSML｜ calls>",
			"```javascript\nlog(glob(\"**/*\"));\nlog(readFile(\"slug.go\"));\n```"},
		{"invoke of a code tool with the script as a parameter",
			"<function_calls><invoke name=\"execute_js\"><parameter name=\"code\">const r = exec([\"go\", \"test\"]);\nlog(r.code);</parameter></invoke></function_calls>",
			"```javascript\nconst r = exec([\"go\", \"test\"]);\nlog(r.code);\n```"},
		{"dsml string params and an option",
			"<｜DSML｜ invoke name=\"readFile\"><｜DSML｜ parameter name=\"path\" string=\"true\">a.go</｜DSML｜ parameter><｜DSML｜ parameter name=\"limit\" string=\"false\">20</｜DSML｜ parameter></｜DSML｜ invoke>",
			"```javascript\nlog(readFile(\"a.go\", {\"limit\": 20}));\n```"},
		{"function_calls invoke, two calls, prose kept",
			"Let me look.\n<function_calls>\n<invoke name=\"glob\">\n<parameter name=\"pattern\">**/*.go</parameter>\n</invoke>\n<invoke name=\"readFile\">\n<parameter name=\"path\">go.mod</parameter>\n</invoke>\n</function_calls>",
			"Let me look.\n\n```javascript\nlog(glob(\"**/*.go\"));\nlog(readFile(\"go.mod\"));\n```"},
		{"qwen xml, names that do not match fill the open positions",
			"<tool_call>\n<function=editFile>\n<parameter=path>\nx.go\n</parameter>\n<parameter=old_string>\na - b\n</parameter>\n<parameter=new_string>\na + b\n</parameter>\n</function>\n</tool_call>",
			"```javascript\nlog(editFile(\"x.go\", \"a - b\", \"a + b\"));\n```"},
		{"hermes json",
			"<tool_call>\n{\"name\": \"glob\", \"arguments\": {\"pattern\": \"**/*.go\"}}\n</tool_call>",
			"```javascript\nlog(glob(\"**/*.go\"));\n```"},
		{"hermes json with string-encoded arguments",
			"<tool_call>{\"name\": \"exec\", \"arguments\": \"{\\\"argv\\\": [\\\"go\\\", \\\"test\\\"]}\"}</tool_call>",
			"```javascript\nlog(exec([\"go\", \"test\"]));\n```"},
		{"glm arg_key / arg_value",
			"<tool_call>exec\n<arg_key>argv</arg_key>\n<arg_value>[\"go\",\"test\",\"./...\"]</arg_value>\n</tool_call>",
			"```javascript\nlog(exec([\"go\",\"test\",\"./...\"]));\n```"},
		{"glm javascript inside tool_call, stray closing tag",
			"<tool_call>exec([\"ls\"]) && log(exec([\"find\",\".\",\"-name\",\"*.go\"]).stdout)</arg_value></tool_call>",
			"```javascript\nexec([\"ls\"]) && log(exec([\"find\",\".\",\"-name\",\"*.go\"]).stdout)\n```"},
		// The next three are glm-5.3-flash replies as the agentloop CLI got
		// them from Melious (2026-12-21): several opening tags and one
		// closing, </think> mixed in, and call syntax with named arguments.
		{"glm several tool_call tags, one closing, a bare call is logged",
			"<tool_call>listDir()<tool_call>glob(\"**/*.go\")</think><tool_call>exec([\"go\", \"test\", \"./...\"])</arg_value></tool_call>",
			"```javascript\nlog(listDir());\nlog(glob(\"**/*.go\"));\nlog(exec([\"go\", \"test\", \"./...\"]));\n```"},
		{"glm named arguments in call syntax, prose kept",
			"</think>I'll start by exploring the project structure.<tool_call>exec(argv: [\"ls\", \"-la\"])</arg_value></tool_call><tool_call>glob(pattern: \"**/*.go\")</arg_value></tool_call>",
			"</think>I'll start by exploring the project structure.\n\n```javascript\nlog(exec([\"ls\", \"-la\"]));\nlog(glob(\"**/*.go\"));\n```"},
		{"glm statements with stray semicolons",
			"<tool_call>exec([\"ls\"]) && listDir();;</think><tool_call>exec([\"go\", \"test\", \"./...\"]);</arg_value></tool_call>",
			"```javascript\nexec([\"ls\"]) && listDir();;\nlog(exec([\"go\", \"test\", \"./...\"]));\n```"},
		{"glm reply that stops before the closing tag",
			"<tool_call>listDir()<tool_call>glob('**/*.go')",
			"```javascript\nlog(listDir());\nlog(glob('**/*.go'));\n```"},
		{"glm name and one key: value without parentheses",
			"<tool_call>exec argv:[\"go\",\"test\",\"./...\"]</arg_value></tool_call>",
			"```javascript\nlog(exec([\"go\",\"test\",\"./...\"]));\n```"},
		{"kimi",
			"<|tool_calls_section_begin|><|tool_call_begin|>functions.readFile:0<|tool_call_argument_begin|>{\"path\": \"main.go\"}<|tool_call_end|><|tool_calls_section_end|>",
			"```javascript\nlog(readFile(\"main.go\"));\n```"},
		{"answer is called, not logged",
			"<tool_call>{\"name\": \"answer\", \"arguments\": {\"result\": \"done\"}}</tool_call>",
			"```javascript\nanswer(\"done\");\n```"},
		{"undeclared function gets its arguments as one object",
			"<tool_call>{\"name\": \"bash\", \"arguments\": {\"command\": \"ls\", \"timeout\": 5}}</tool_call>",
			"```javascript\nlog(bash({\"command\": \"ls\", \"timeout\": 5}));\n```"},
	}
	for _, c := range cases {
		got, ok := agentloop.NativeToolCalls.Adapt(c.reply, workspaceFns)
		if !ok || got != c.want {
			t.Errorf("%s:\n got %q (ok=%v)\nwant %q", c.name, got, ok, c.want)
		}
	}
}

// A reply the adapters do not recognise is left alone, so the loop's own
// handling (a prose answer, or the no-script correction) still applies.
func TestNativeToolCallsLeavesOtherRepliesAlone(t *testing.T) {
	for _, reply := range []string{
		"The tests pass now.",
		"```javascript\nanswer(1)\n```",
		"<tool_call>\nreadFile inventory.go\n</tool_call>",
		"Use <tool_call> tags to call tools.",
		`{"name": "readFile", "arguments": {"path": "a"}}`,
	} {
		if got, ok := agentloop.NativeToolCalls.Adapt(reply, workspaceFns); ok {
			t.Errorf("Adapt(%q) = %q, want it left alone", reply, got)
		}
	}
}
