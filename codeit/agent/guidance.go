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
// (docs/bench/05-real-bugs.md). Change it only with a measurement.
const workingOnCode = "## Working on code\n\n" +
	"- One script can make many calls. Find the places with grep, then read all of them in the same script: `for (const [p, offset] of [[\"a.go\", 120], [\"b.go\", 40]]) log(p, readFile(p, {offset, limit: 80}));`\n" +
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
