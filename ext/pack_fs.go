package ext

import (
	"context"
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/dop251/goja"

	"github.com/mind-vm/thinking-core/sandbox"
)

// WorkspaceOptions tunes WorkspacePack. The zero value is usable: every
// field falls back to a documented default.
type WorkspaceOptions struct {
	// MaxFileBytes caps a single readFile and skips larger files during
	// grep. Zero uses 1 MiB. The cap exists because the loop threads a
	// script's return value forward in full — an accidental read of a
	// huge file is a context-window problem, not just a slow one.
	MaxFileBytes int64

	// MaxResults caps how many entries glob, grep, and listDir return.
	// Zero uses 500.
	MaxResults int

	// MaxWalkFiles bounds how many entries a single glob or grep visits
	// before giving up, so a pattern pointed at an enormous tree fails
	// loudly instead of hanging the run. Zero uses 50,000.
	MaxWalkFiles int

	// RequireReadBeforeWrite refuses a writeFile or editFile on a path
	// the run has not read. An edit composed from memory is how
	// "does not contain that text" happens; reading first is what a
	// person does and what the refusal asks for. It also keeps a run from
	// overwriting a file it did not know was there. A file the run wrote
	// itself counts as read.
	RequireReadBeforeWrite bool

	// PreRead are paths the run may write without reading, because
	// their contents were already put in front of the model — a
	// preloaded workspace has been read in every sense that matters.
	PreRead []string

	// SkipDirs are directory names never descended into. Nil uses
	// {".git"} — not source, frequently enormous, and its config can
	// hold credentials. Set explicitly to add vendor trees.
	SkipDirs []string

	// Refuse, when it returns a non-empty reason, refuses a writeFile or
	// editFile on that path outright: before the policy, and without
	// asking anyone. It is for files no one should change by hand
	// — a lockfile, generated code — where a yes in the approval prompt
	// would still be the wrong change. The reason reaches the model
	// verbatim, so it should name what to do instead.
	Refuse func(rel string) string

	// BeforeWrite runs once a mutation is authorised and before anything
	// is written, with the path about to change. It is where a caller
	// records the state the change will be compared against.
	BeforeWrite func(ctx context.Context, rel string)
}

func (o WorkspaceOptions) maxFileBytes() int64 {
	if o.MaxFileBytes <= 0 {
		return 1 << 20
	}
	return o.MaxFileBytes
}

func (o WorkspaceOptions) maxResults() int {
	if o.MaxResults <= 0 {
		return 500
	}
	return o.MaxResults
}

func (o WorkspaceOptions) maxWalkFiles() int {
	if o.MaxWalkFiles <= 0 {
		return 50_000
	}
	return o.MaxWalkFiles
}

func (o WorkspaceOptions) skipDirs() []string {
	if o.SkipDirs == nil {
		return []string{".git"}
	}
	return o.SkipDirs
}

// WorkspacePack exposes a project directory to the agent: readFile, readFiles,
// writeFile, editFile, listDir, glob, and grep.
//
// Every path is resolved by root, an *os.Root, so ".." and symlinks
// cannot escape the directory the caller opened — the confinement is
// enforced by the runtime rather than by path arithmetic here, which is
// where this kind of thing is usually got wrong.
//
// Reads are Read calls, which DefaultPolicy allows. writeFile and editFile
// are Write calls, so the policy decides them and, when it says Approve and
// the sandbox's gate has someone to ask, the user is asked. Both share one
// grant per path, so approving an edit does not then prompt again for a write
// to the same file.
func WorkspacePack(ctx context.Context, root *os.Root, opts WorkspaceOptions) sandbox.Pack {
	w := &workspace{ctx: ctx, root: root, opts: opts}
	for _, p := range opts.PreRead {
		w.markRead(p)
	}

	return sandbox.Pack{
		Name:        "workspace",
		Description: "Read and change files in the project — readFile, readFiles, writeFile, editFile, listDir, glob, grep",
		Prompt: `// --- Workspace ---
// Paths are relative to the project root. ".." and absolute paths are refused.
/** Read a text file. offset is a 1-based LINE number, limit a line count. */
declare function readFile(path: string, opts?: { offset?: number; limit?: number }): string;
/** Read many files at once: { path: content }. "a.go:100-180" reads only those lines. log() prints the result readably. */
declare function readFiles(paths: string[]): Record<string, string>;
// Source code is full of backticks, quotes and \n, and inside a JavaScript string they break: a backtick ends
// a template literal, and \n turns into a line break in the file. So this sandbox has raw text blocks, like a heredoc
// in a shell. Everything from <<<END to a line that is only END is taken as it stands; never escape anything in it:
//   writeFile("a.go", <<<END
//   package a
//
//   var s = ` + "`raw\\n`" + `
//   END
//   );
/** Create or replace a file, making parent directories as needed. Returns true. */
declare function writeFile(path: string, content: string): boolean;
/** Replace find with replace in a file. find must appear EXACTLY once unless {all:true}. Returns the number of replacements. */
declare function editFile(path: string, find: string, replace: string, opts?: { all?: boolean }): number;
/** List one directory (default the project root). */
declare function listDir(path?: string): Array<{ name: string; path: string; dir: boolean; size: number }>;
/** Find files by glob. ** matches across directories, e.g. "src/**\/*.go". */
declare function glob(pattern: string): string[];
/** Search file contents by regular expression (Go syntax, RE2). context: 20 returns the 20 lines before and after each match too, so most matches need no readFile; from is then the first line of text. */
declare function grep(pattern: string, opts?: { glob?: string; limit?: number; ignoreCase?: boolean; context?: number }): Array<{ path: string; line: number; text: string; from?: number }>;`,
		HelpEntries: map[string]string{
			"readFile": `readFile(path, opts?) — Read a text file, relative to the project root.
  opts.offset is a 1-based LINE number; opts.limit is a count of lines.
  A file over the size cap comes back truncated, with a marker saying so.
  Example: readFile("src/main.go", { offset: 40, limit: 20 });`,
			"readFiles": `readFiles(paths) — Read many files in one call. Returns { path: content }.
  "path:first-last" reads only those lines, counted from 1; the key keeps the range.
  A path that cannot be read has the reason as its entry; it throws only when none can.
  Example: log(readFiles(["src/main.go:40-90", "src/util.go"]));`,
			"writeFile": `writeFile(path, content) — Create or replace a file. Parent directories are created.
  content must be a string: join an array of lines, JSON.stringify data.
  Needs permission the first time it touches a given path.
  Example: writeFile("docs/notes.md", "# Notes\n");`,
			"editFile": `editFile(path, find, replace, opts?) — Replace an exact substring in a file.
  find must occur EXACTLY once, or it throws and nothing is written — pass
  {all: true} to replace every occurrence. Returns how many were replaced.
  Prefer this over writeFile for a change to part of a file.
  Example: editFile("src/main.go", "oldName", "newName");`,
			"listDir": `listDir(path?) — List one directory, default the project root.
  Returns [{name, path, dir, size}]. Not recursive; use glob for that.
  Example: listDir("src");`,
			"glob": `glob(pattern) — Find files by pattern, relative to the project root.
  ** matches across directories, * within one segment.
  Example: glob("**/*_test.go");`,
			"grep": `grep(pattern, opts?) — Search file contents with a Go (RE2) regular expression.
  opts.glob narrows which files are searched; opts.ignoreCase folds case;
  opts.limit caps matches; opts.context adds the lines around each match, and
  matches close to each other come as one entry. Binary and oversized files are skipped.
  Example: grep("func Test\\w+", { glob: "**/*.go", limit: 50 });`,
		},
		Funcs: []sandbox.FuncSpec{
			{
				Name:     "readFile",
				Simulate: w.simulateFor("readFile"),
				Class:    sandbox.Read,
				// A read answered from the record never reaches the handler,
				// but the script has the text, so a write after it may go on.
				Validate: func(c sandbox.Call) error {
					if c.Replayed() {
						w.runFor(c).knows(c.String(0))
					}
					return nil
				},
				Handler: func(c sandbox.Call) (any, error) {
					return w.real().readFile(c.String(0), c.Map(1)), nil
				},
			},
			{
				Name:     "readFiles",
				Simulate: w.simulateFor("readFiles"),
				Class:    sandbox.Read,
				Validate: func(c sandbox.Call) error {
					if c.Replayed() {
						r := w.runFor(c)
						for _, name := range pathList(c.Arg(0)) {
							path, _, _ := r.splitRange(name)
							r.knows(path)
						}
					}
					return nil
				},
				Handler: func(c sandbox.Call) (any, error) {
					return w.real().readFiles(pathList(c.Arg(0))), nil
				},
			},
			{
				Name:     "writeFile",
				Simulate: w.simulateFor("writeFile"),
				Class:    sandbox.Write,
				Targets:  w.mutationTargets,
				Validate: func(c sandbox.Call) error {
					if err := requireText(c, 1, "the content", contentAdvice); err != nil {
						return err
					}
					return w.runFor(c).validateWrite(c.String(0), c.Replayed())
				},
				Ask:       askToModify,
				GrantName: workspaceWriteGrant,
				GrantKey:  pathKey,
				Handler: func(c sandbox.Call) (any, error) {
					return w.real().writeFile(c.String(0), c.String(1)), nil
				},
			},
			{
				Name:     "editFile",
				Simulate: w.simulateFor("editFile"),
				Class:    sandbox.Write,
				Targets:  w.mutationTargets,
				Validate: func(c sandbox.Call) error {
					if err := requireText(c, 1, "the text to find", findAdvice); err != nil {
						return err
					}
					if err := requireText(c, 2, "the replacement", replaceAdvice); err != nil {
						return err
					}
					return w.runFor(c).validateEdit(c.String(0), c.String(1), c.Map(3), c.Replayed())
				},
				Ask:       askToModify,
				GrantName: workspaceWriteGrant,
				GrantKey:  pathKey,
				Handler: func(c sandbox.Call) (any, error) {
					return w.real().editFile(c.String(0), c.String(1), c.String(2), c.Map(3)), nil
				},
			},
			{
				Name:     "listDir",
				Simulate: w.simulateFor("listDir"),
				Class:    sandbox.Read,
				Handler: func(c sandbox.Call) (any, error) {
					return w.real().listDir(c.String(0)), nil
				},
			},
			{
				Name:     "glob",
				Simulate: w.simulateFor("glob"),
				Class:    sandbox.Read,
				Handler: func(c sandbox.Call) (any, error) {
					return w.real().globFiles(c.String(0)), nil
				},
			},
			{
				Name:     "grep",
				Simulate: w.simulateFor("grep"),
				Class:    sandbox.Read,
				// As for readFile. What was shown is known only from the
				// files, so the search runs again; it marks and shows nothing.
				Validate: func(c sandbox.Call) error {
					if c.Replayed() && optInt(c.Map(1), "context") > 0 {
						w.runFor(c).grepMarks(c.String(0), c.Map(1))
					}
					return nil
				},
				Handler: func(c sandbox.Call) (any, error) {
					return w.real().grep(c.String(0), c.Map(1)), nil
				},
			},
		},
		Install: func(sb *sandbox.Sandbox) { w.rt, w.sb = sb.Runtime(), sb },
	}
}

// workspaceWriteGrant is the grant writeFile and editFile share: what a
// person approves is changing a path, not which primitive did it.
const workspaceWriteGrant = "workspace.write"

func pathKey(c sandbox.Call) string {
	if len(c.Targets) == 0 {
		return ""
	}
	return c.Targets[0]
}

func askToModify(c sandbox.Call) string {
	return fmt.Sprintf("Allow the agent to modify %s?", pathKey(c))
}

// mutationTargets is the path a writeFile or editFile is aimed at, in the
// normalised form the grants and the policy both see. A path that does not
// resolve has no target; Validate refuses it before anything asks.
func (w *workspace) mutationTargets(args []any) []string {
	name, _ := argAt(args, 0).(string)
	rel, err := w.rel(name)
	if err != nil {
		return nil
	}
	return []string{rel}
}

func argAt(args []any, i int) any {
	if i < len(args) {
		return args[i]
	}
	return nil
}

type workspace struct {
	ctx  context.Context
	root *os.Root
	opts WorkspaceOptions
	rt   *goja.Runtime
	sb   *sandbox.Sandbox

	// read is every path readFile has returned this run, plus whatever
	// PreRead named. It gates mutations under RequireReadBeforeWrite.
	read map[string]bool
}

// markRead records a path as read, so a later write may proceed.
func (w *workspace) markRead(rel string) {
	if w.read == nil {
		w.read = map[string]bool{}
	}
	w.read[rel] = true
}

// requireRead refuses a mutation of a file the run has not looked at.
// The refusal names the file and the one call that unblocks it: in this
// loop the error string is the only documentation the model re-reads.
func (w *wsRun) requireRead(tool, rel string) error {
	if !w.opts.RequireReadBeforeWrite || w.wasRead(rel) {
		return nil
	}
	if _, err := w.b.Stat(rel); err != nil {
		return nil // a new file has nothing to read
	}
	return fmt.Errorf("%s: %s has not been read this run — call readFile(%q) first, then edit what it actually contains", tool, rel, rel)
}

// --- path handling --------------------------------------------------

// rel normalises a path from the script into one relative to the root.
//
// os.Root would refuse an escape anyway; rejecting absolute paths and
// obvious traversal here just makes the refusal say something useful
// instead of surfacing a syscall error. Note that "/etc/passwd" is
// refused rather than quietly reinterpreted as "etc/passwd" under the
// root — silently answering a different question than the one asked is
// how a caller comes to believe it read something it did not.
func (w *workspace) rel(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return ".", nil
	}
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return "", fmt.Errorf("path %q is absolute; paths are relative to the project root", p)
	}
	clean := path.Clean(filepathToSlash(p))
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("path %q leaves the project root", p)
	}
	return clean, nil
}

func filepathToSlash(p string) string { return strings.ReplaceAll(p, `\`, "/") }

func (w *workspace) throw(format string, args ...any) {
	panic(w.rt.NewGoError(fmt.Errorf(format, args...)))
}

// refuse applies WorkspaceOptions.Refuse. It runs before requireRead and
// before the gate asks anyone: reading a file first does not make it
// editable, and nobody should be asked to approve a change that is wrong
// either way.
func (w *workspace) refuse(tool, rel string) error {
	if w.opts.Refuse == nil {
		return nil
	}
	if reason := w.opts.Refuse(rel); reason != "" {
		w.sb.Emit(sandbox.Event{Kind: sandbox.EventError, Summary: tool + " refused: " + rel, Detail: reason})
		return fmt.Errorf("%s: %s", tool, reason)
	}
	return nil
}

// beforeWrite applies WorkspaceOptions.BeforeWrite.
func (w *workspace) beforeWrite(rel string) {
	if w.opts.BeforeWrite != nil {
		w.opts.BeforeWrite(w.ctx, rel)
	}
}
