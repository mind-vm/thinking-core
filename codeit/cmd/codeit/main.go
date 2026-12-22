// Command codeit is a coding agent for the terminal. So far it has the
// headless `run`; the TUI is phase 3 of PLAN.md.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/mind-vm/thinking-core/agentloopsql"
	"github.com/mind-vm/thinking-core/codeit/agent"
	"github.com/mind-vm/thinking-core/codeit/config"
	"github.com/mind-vm/thinking-core/codeit/trace"
)

const usage = `usage: codeit run [flags] "what to do"
       codeit sessions

codeit run sends one message and prints the answer to stdout; what the agent
does on the way goes to stderr. At a terminal it asks before changes and
commands. Without one, whatever needs a yes is refused; see --mode.

Files live in $CODEIT_HOME, default ~/.codeit: settings.json, sessions.db,
traces/. Exit codes: 0 done, 1 failed, 2 out of steps, 3 usage, 130 stopped.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// A second Ctrl-C kills: the first may be waiting on a command.
	context.AfterFunc(ctx, stop)
	code := cli(ctx, os.Args[1:], env{in: os.Stdin, out: os.Stdout, err: os.Stderr, getenv: os.Getenv, terminal: isTerminal(os.Stdin)})
	stop()
	os.Exit(code)
}

const (
	exitOK       = 0
	exitFailed   = 1
	exitMaxSteps = 2
	exitUsage    = 3
	exitStopped  = 130
)

// env is what the command takes from the process, so a test can supply it.
type env struct {
	in       io.Reader
	out, err io.Writer
	getenv   func(string) string
	terminal bool
}

func cli(ctx context.Context, args []string, e env) int {
	if len(args) == 0 {
		fmt.Fprint(e.err, usage)
		return exitUsage
	}
	switch args[0] {
	case "run":
		return runCmd(ctx, args[1:], e)
	case "sessions":
		return sessionsCmd(ctx, args[1:], e)
	case "help", "-h", "--help":
		fmt.Fprint(e.out, usage)
		return exitOK
	}
	fmt.Fprintf(e.err, "codeit: unknown command %q\n\n%s", args[0], usage)
	return exitUsage
}

type runFlags struct {
	model, mode, session, cwd string
	cont, asJSON              bool
	maxSteps                  int
}

func runCmd(ctx context.Context, args []string, e env) int {
	var f runFlags
	fs := flag.NewFlagSet("codeit run", flag.ContinueOnError)
	fs.SetOutput(e.err)
	fs.StringVar(&f.model, "model", "", "the model, as name or provider:name (default: from the settings)")
	fs.StringVar(&f.mode, "mode", "", "ask, auto-edit, auto or plan (default: from the settings)")
	fs.StringVar(&f.session, "session", "", "continue this session")
	fs.BoolVar(&f.cont, "continue", false, "continue this workspace's latest session")
	fs.StringVar(&f.cwd, "cwd", "", "the workspace (default: the current directory)")
	fs.BoolVar(&f.asJSON, "json", false, "write every message of the run to stdout as one JSON object per line")
	fs.IntVar(&f.maxSteps, "max-steps", 0, fmt.Sprintf("cap on model calls (default %d)", agent.DefaultMaxSteps))
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitOK
		}
		return exitUsage
	}
	message := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if message == "" || (f.cont && f.session != "") || f.maxSteps < 0 {
		fmt.Fprint(e.err, usage)
		return exitUsage
	}
	code, err := run(ctx, f, message, e)
	if err != nil {
		fmt.Fprintln(e.err, "codeit:", err)
	}
	return code
}

func run(ctx context.Context, f runFlags, message string, e env) (code int, err error) {
	home, root, err := places(f.cwd, e)
	if err != nil {
		return exitFailed, err
	}
	settings, warnings, err := config.Load(home, root)
	if err != nil {
		return exitFailed, err
	}
	model, err := settings.Resolve(f.model, e.getenv)
	if err != nil {
		return exitFailed, err
	}
	if f.mode == "" {
		f.mode = settings.Mode
	}
	mode, err := agent.ParseMode(f.mode)
	if err != nil {
		return exitUsage, err
	}
	store, err := openStore(home)
	if err != nil {
		return exitFailed, err
	}
	defer store.Close()
	session := f.session
	switch {
	case session != "":
		// A mistyped id must not quietly start an empty session.
		ok, err := store.Exists(ctx, session)
		if err != nil {
			return exitFailed, err
		}
		if !ok {
			return exitFailed, fmt.Errorf("no session %s", session)
		}
	case f.cont:
		if session, err = latest(ctx, store, root); err != nil {
			return exitFailed, err
		}
	default:
		session = newSession(root)
	}
	log, err := trace.Open(filepath.Join(home, "traces"), session, nil)
	if err != nil {
		return exitFailed, err
	}
	defer func() {
		if cerr := log.Close(); cerr != nil && err == nil {
			fmt.Fprintln(e.err, "codeit:", cerr)
		}
	}()

	a, more, err := agent.New(agent.Config{
		Root: root, Home: home, SessionID: session, Store: store, Model: model, Mode: mode,
		AllowCommands: settings.AllowCommands,
		// --json is for a program, and a program has no y key.
		Attended: e.terminal && !f.asJSON,
		Trace:    log, MaxSteps: f.maxSteps,
	})
	if err != nil {
		return exitFailed, err
	}
	defer a.Close()
	for _, w := range append(warnings, more...) {
		fmt.Fprintln(e.err, "codeit:", w)
	}

	msgs, err := a.Run(ctx, message)
	if err != nil {
		return exitFailed, err
	}
	var done agent.Done
	if f.asJSON {
		done = showJSON(msgs, e.out)
	} else {
		done = showText(ctx, msgs, e, session)
	}
	switch {
	case ctx.Err() != nil:
		return exitStopped, errors.New("stopped; --continue picks the session up")
	case done.Result.Status == "max_iterations":
		return exitMaxSteps, errors.New("out of steps before the task was done; --continue goes on")
	case done.Err != nil:
		return exitFailed, done.Err
	}
	return exitOK, nil
}

// places are codeit's own directory and the workspace.
func places(cwd string, e env) (home, root string, err error) {
	home = e.getenv("CODEIT_HOME")
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return "", "", err
		}
		home = filepath.Join(h, ".codeit")
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return "", "", err
	}
	if cwd == "" {
		if cwd, err = os.Getwd(); err != nil {
			return "", "", err
		}
	}
	if root, err = filepath.Abs(cwd); err != nil {
		return "", "", err
	}
	// One workspace, one name: /tmp and /private/tmp are the same place.
	root, err = filepath.EvalSymlinks(root)
	return home, root, err
}

func openStore(home string) (*agentloopsql.Store, error) {
	return agentloopsql.Open(filepath.Join(home, "sessions.db"), nil)
}

// A session's id starts with its workspace, which the database has no column
// for, so that --continue in one project never resumes another's.
func workspacePrefix(root string) string {
	sum := sha256.Sum256([]byte(root))
	return hex.EncodeToString(sum[:4]) + "-"
}

func newSession(root string) string {
	var b [3]byte
	_, _ = rand.Read(b[:]) // never fails since Go 1.24
	return workspacePrefix(root) + time.Now().Format("20060102-150405") + "-" + hex.EncodeToString(b[:])
}

func workspaceSessions(ctx context.Context, store *agentloopsql.Store, root string) ([]agentloopsql.SessionInfo, error) {
	all, err := store.List(ctx, 0)
	if err != nil {
		return nil, err
	}
	var out []agentloopsql.SessionInfo
	for _, s := range all {
		if strings.HasPrefix(s.ID, workspacePrefix(root)) {
			out = append(out, s)
		}
	}
	return out, nil
}

func latest(ctx context.Context, store *agentloopsql.Store, root string) (string, error) {
	list, err := workspaceSessions(ctx, store, root)
	if err != nil {
		return "", err
	}
	if len(list) == 0 {
		return "", fmt.Errorf("no session in %s to continue", root)
	}
	return list[0].ID, nil
}

func sessionsCmd(ctx context.Context, args []string, e env) int {
	fs := flag.NewFlagSet("codeit sessions", flag.ContinueOnError)
	fs.SetOutput(e.err)
	cwd := fs.String("cwd", "", "the workspace (default: the current directory)")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	err := func() error {
		home, root, err := places(*cwd, e)
		if err != nil {
			return err
		}
		store, err := openStore(home)
		if err != nil {
			return err
		}
		defer store.Close()
		list, err := workspaceSessions(ctx, store, root)
		for _, s := range list {
			fmt.Fprintf(e.out, "%s  %s  %s\n", s.ID, s.UpdatedAt.Local().Format("2006-01-02 15:04"), oneLine(s.Opening, 60))
		}
		return err
	}()
	if err != nil {
		fmt.Fprintln(e.err, "codeit:", err)
		return exitFailed
	}
	return exitOK
}
