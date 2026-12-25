package agent

import (
	"time"

	"github.com/mind-vm/gpy"
	"github.com/mind-vm/gpy/adapters/thinkingcore"
)

// Languages a session can write its scripts in. A session keeps the one it
// began with: its history and its state are written in it.
const (
	JavaScript = "javascript"
	Python     = "python"
)

// newPython is the language of a session in Python. The pool runs its scripts
// in this process: codeit has one user, whose own model writes them.
func newPython() (*thinkingcore.Language, *gpy.Pool, error) {
	pool, err := gpy.NewPool(gpy.PoolConfig{Isolation: gpy.InProcess, MaxConcurrent: 1, MemoryBudget: pythonLimits.Memory})
	if err != nil {
		return nil, nil, err
	}
	lang, err := thinkingcore.NewLanguage(thinkingcore.Config{Pool: pool, Limits: pythonLimits, Funcs: pythonFuncs})
	return lang, pool, err
}

var pythonLimits = gpy.Limits{
	Memory:   256 << 20,
	ExecTime: 30 * time.Second, // as for a script in JavaScript
	// gpy counts host calls here and stops after a minute, in the middle of a
	// test suite or while a person reads what they are asked to approve.
	Timeout:   runTimeout,
	Steps:     gpy.Unlimited, // ExecTime is the limit
	HostCalls: 10_000,        // a script that goes through a repository
}

// pythonFuncs is how the packs look in Python. They describe themselves in
// TypeScript only, so a function that is missing here cannot be called:
// TestPythonHasEveryFunction compares the two.
//
// exec is called run, because exec is something else in Python.
var pythonFuncs = []thinkingcore.Func{
	{Name: "readFile", Options: []string{"offset", "limit"},
		Signature: "def read_file(path: str, offset: int | None = None, limit: int | None = None) -> str",
		Doc:       "Read a text file. Paths are relative to the project root, here and below. offset is a 1-based LINE number, limit a line count."},
	{Name: "readFiles",
		Signature: "def read_files(paths: list[str]) -> dict[str, str]",
		Doc:       `Read many files at once: {path: content}. "a.go:100-180" reads only those lines.`},
	{Name: "writeFile",
		Signature: "def write_file(path: str, content: str) -> bool",
		Doc:       "Create or replace a file. Makes parent directories as needed."},
	{Name: "editFile", Options: []string{"all"},
		Signature: "def edit_file(path: str, find: str, replace: str, all: bool = False) -> int",
		Doc:       "Replace find with replace in a file. find must appear EXACTLY once unless all=True. Returns the number of replacements."},
	{Name: "listDir",
		Signature: "def list_dir(path: str = \".\") -> list[dict]",
		Doc:       "List one directory: [{'name': str, 'path': str, 'dir': bool, 'size': int}]."},
	{Name: "glob",
		Signature: "def glob(pattern: str) -> list[str]",
		Doc:       `Find files by glob. ** matches across directories, e.g. "src/**/*.go".`},
	{Name: "grep", Options: []string{"glob", "limit", "ignoreCase", "context"},
		Signature: "def grep(pattern: str, files: str | None = None, limit: int | None = None, ignore_case: bool = False, context: int = 0) -> list[dict]",
		Doc: "Search file contents by regular expression (Go syntax, RE2): [{'path': str, 'line': int, 'text': str}]. files is a glob. " +
			"context=20 returns the 20 lines before and after each match too, so most matches need no read_file; the key 'from' is then the first line of text."},
	{Name: "exec", Options: []string{"cwd", "timeoutMs", "input", "env"},
		Signature: "def run(argv: list[str], cwd: str | None = None, timeout_ms: int | None = None, input: str | None = None, env: dict[str, str] | None = None) -> dict",
		Doc: "Run a command. argv is a LIST, there is no shell, so no quoting, pipes or globs. Returns {'stdout': str, 'stderr': str, 'code': int, 'timedOut': bool}: " +
			"a non-zero exit is returned, not raised, so check 'code'. cwd is relative to the project root, timeout_ms is 30000 by default. Needs permission per command."},
	{Name: "note",
		Signature: "def note(text: str) -> None",
		Doc:       "Writes down what you now know, what is still missing, and what you do next. It does nothing else; you see it again in every later turn."},
	{Name: "ask",
		Signature: "def ask(question: dict) -> object",
		Doc: "Ask the user and wait for the answer. {'type': 'confirm', 'message': str} returns a bool, {'type': 'choice', 'message': str, 'options': list[str]} the chosen option, " +
			"{'type': 'text', 'message': str} what they typed."},
	{Name: "fetch", Options: []string{"headers"},
		Signature: "def fetch(url: str, headers: dict[str, str] | None = None) -> dict",
		Doc:       "HTTP GET: {'status': int, 'body': str, 'headers': dict}. Asks the user if the domain is not allowed yet."},
	{Name: "http", Options: []string{"method", "body", "headers"},
		Signature: "def http_request(url: str, method: str, body: str | None = None, headers: dict[str, str] | None = None) -> dict",
		Doc:       "Like fetch, with another method: POST, PUT, PATCH or DELETE."},
	{Name: "allowUrls",
		Signature: "def allow_urls(domains: list[str]) -> bool",
		Doc:       "Ask for several domains at once, before fetching in a loop."},
	{Name: "htmlToMarkdown",
		Signature: "def html_to_markdown(html: str) -> str",
		Doc:       "Make a fetched page readable."},
	{Name: "ai",
		Signature: "def ai(prompt: str, system: str | None = None) -> str",
		Doc:       "Free-text LLM call: summarize, classify, translate."},
	{Name: "aiJSON",
		Signature: "def ai_json(prompt: str, schema: object = None) -> object",
		Doc:       "LLM call that returns parsed JSON. schema is an example value of the shape you want. The result is not validated."},
	{Name: "skillList",
		Signature: "def skill_list() -> list[dict]",
		Doc:       "List the available skills: [{'name': str, 'description': str, 'type': str}]."},
	{Name: "skillGet",
		Signature: "def skill_get(name: str) -> str",
		Doc:       "Read a skill's instructions, before using it."},
}

// notInPython are functions left out on purpose, each with its reason.
var notInPython = map[string]string{
	"require":      "loads JavaScript modules",
	"_md_links":    "behind a JavaScript module; re does it",
	"_md_headings": "behind a JavaScript module; re does it",
	"_md_items":    "behind a JavaScript module; re does it",
	"_md_sections": "behind a JavaScript module; re does it",
	"_md_plain":    "behind a JavaScript module; re does it",
}
