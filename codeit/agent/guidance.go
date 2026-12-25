package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// workingOnCode is what the core's prompt does not say, because it is true
// of code and not of every task. Models with one tool call per turn in their
// bones read one file per script, and in a repository of any size that is
// where their calls went: on three past bugs of thinking-core glm-5.3-flash
// needed 56 calls with this text and 93 without
// (docs/bench/05-real-bugs.md). The first line names readFiles because the
// function alone changes nothing: a model uses it, one file at a time. Change
// the text only with a measurement; bench/cmd/probe takes a minute.
const workingOnCode = "## Working on code\n\n" +
	"- Read everything you need in one go. Find the places with grep, then `log(readFiles([\"a.go:120-200\", \"b.go:40-90\", \"c.go\"]))`.\n" +
	"- Once you know the cause, make the change. Several edits and the test run fit into one script.\n" +
	"- Answer when the tests that cover the change pass.\n\n"

// workingOnPython is the same for scripts in Python, with what they trip over
// instead: of eight failures of glm-5.3-flash at writing files, four tried to
// import the Python file they had just written, and two were quotes. The
// sentence about tabs is from a run that indented Go with \t in a raw text.
// Its wording has not been measured.
const workingOnPython = "## Working on code\n\n" +
	"- Read everything you need in one go. Find the places with grep, then `for path, text in read_files([\"a.go:120-200\", \"b.go:40-90\", \"c.go\"]).items(): print(path, text, sep=\"\\n\")`.\n" +
	"- Write source code as r\"\"\"...\"\"\". Everything in it stays as you type it, so \\n is a backslash and an n, and a tab has to be a real tab, not \\t. If it contains \"\"\", use r'''...'''.\n" +
	"- run([\"go\", \"test\", \"./...\"]) starts a program; there is no subprocess. A Python file you write cannot be imported in your script either, so test it with run([\"python3\", \"file.py\"]).\n" +
	"- Once you know the cause, make the change. Several edits and the test run fit into one script.\n" +
	"- Answer when the tests that cover the change pass.\n\n"

// maxTopLevel bounds the listing in the prompt; a home directory has hundreds.
const maxTopLevel = 60

// workspaceInfo spares the model the script that looks around first.
func workspaceInfo(root string, now time.Time) string {
	kind := "not a git repository"
	// A file in a worktree, a directory elsewhere.
	if _, err := os.Stat(filepath.Join(root, ".git")); err == nil {
		kind = "a git repository"
	}
	entries, _ := os.ReadDir(root)
	var top []string
	for _, e := range entries {
		name := e.Name()
		if name == ".git" {
			continue
		}
		if len(top) == maxTopLevel {
			top = append(top, "…")
			break
		}
		if e.IsDir() {
			name += "/"
		}
		// A file name is the repository's text, and a line break in one
		// would let it write into the prompt.
		top = append(top, strings.Join(strings.Fields(name), " "))
	}
	return fmt.Sprintf("## Workspace\n\n- Platform: %s, date: %s, %s\n- Top level: %s\n\n",
		runtime.GOOS, now.Format("2006-01-02"), kind, strings.Join(top, " "))
}
