// Command codeit is a coding agent for the terminal: a full-screen session,
// or one message with `run`.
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
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/mind-vm/thinking-core/agentloopsql"
	"github.com/mind-vm/thinking-core/codeit/agent"
	"github.com/mind-vm/thinking-core/codeit/config"
	"github.com/mind-vm/thinking-core/codeit/herdr"
	"github.com/mind-vm/thinking-core/codeit/trace"
)

const usage = `usage: codeit [flags]                    a session on the full screen
       codeit run [flags] "what to do"   one message, answer on stdout
       codeit sessions                   this workspace's sessions
       codeit prompt [--review]          what the model is told, or its own
                                         reading of that as a developer

codeit run sends one message and prints the answer to stdout; what the agent
does on the way goes to stderr. At a terminal it asks before changes and
commands. Without one, whatever needs a yes is refused; see --mode.

Files live in $CODEIT_HOME, default ~/.codeit: settings.json, sessions.db,
traces/. Exit codes: 0 done, 1 failed, 2 out of steps or tokens, 3 usage, 130 stopped.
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
	// waiting is told the question a person has to answer, and "" when they did.
	waiting func(question string)
}

func cli(ctx context.Context, args []string, e env) int {
	// Flags alone belong to the session, as in `codeit --continue`.
	if len(args) == 0 || strings.HasPrefix(args[0], "-") && !slices.Contains([]string{"-h", "--help"}, args[0]) {
		return screenCmd(ctx, args, e)
	}
	switch args[0] {
	case "run":
		return runCmd(ctx, args[1:], e)
	case "prompt":
		return promptCmd(ctx, args[1:], e)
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
	language                  string
	cont, asJSON              bool
	maxSteps, maxTokens       int
}

// bind registers what both ways to run have in common.
func (f *runFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&f.model, "model", "", "the model, as name or provider:name (default: from the settings)")
	fs.StringVar(&f.mode, "mode", "", "ask, auto-edit, auto or plan (default: from the settings)")
	fs.StringVar(&f.language, "language", "", "what the model writes its scripts in, javascript or python; a session keeps its own (default: from the settings)")
	fs.StringVar(&f.session, "session", "", "continue this session")
	fs.BoolVar(&f.cont, "continue", false, "continue this workspace's latest session")
	fs.StringVar(&f.cwd, "cwd", "", "the workspace (default: the current directory)")
	fs.IntVar(&f.maxSteps, "max-steps", 0, fmt.Sprintf("cap on model calls per message (default %d)", agent.DefaultMaxSteps))
	fs.IntVar(&f.maxTokens, "max-tokens", 0, "stop a message that has used this many tokens, cached ones included (default no limit)")
}

func (f *runFlags) valid() bool {
	return !(f.cont && f.session != "") && f.maxSteps >= 0 && f.maxTokens >= 0
}

func parse(fs *flag.FlagSet, args []string) (code int, ok bool) {
	switch err := fs.Parse(args); {
	case err == nil:
		return 0, true
	case errors.Is(err, flag.ErrHelp):
		return exitOK, false
	}
	return exitUsage, false
}

func runCmd(ctx context.Context, args []string, e env) int {
	var f runFlags
	fs := flag.NewFlagSet("codeit run", flag.ContinueOnError)
	fs.SetOutput(e.err)
	f.bind(fs)
	fs.BoolVar(&f.asJSON, "json", false, "write every message of the run to stdout as one JSON object per line")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	message := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if message == "" || !f.valid() {
		fmt.Fprint(e.err, usage)
		return exitUsage
	}
	code, err := run(ctx, f, message, e)
	if err != nil {
		fmt.Fprintln(e.err, "codeit:", err)
	}
	return code
}

// place is the workspace with what all its sessions share.
type place struct {
	home, root string
	settings   config.Settings
	store      *agentloopsql.Store
	warnings   []string
}

func openPlace(cwd string, e env) (*place, error) {
	home, root, err := places(cwd, e)
	if err != nil {
		return nil, err
	}
	p := &place{home: home, root: root}
	if p.settings, p.warnings, err = config.Load(home, root); err != nil {
		return nil, err
	}
	p.store, err = openStore(home)
	return p, err
}

// start is how a session begins.
type start struct {
	id        string // empty starts a new one
	model     config.Resolved
	mode      agent.Mode
	language  string // empty is the settings' for a new session, its own for another
	maxSteps  int
	maxTokens int
	attended  bool // a person answers
}

// flags turns what the user typed into a start.
func (p *place) flags(ctx context.Context, f runFlags, e env) (s start, err error) {
	s = start{id: f.session, language: f.language, maxSteps: f.maxSteps, maxTokens: f.maxTokens}
	if s.model, err = p.settings.Resolve(f.model, e.getenv); err != nil {
		return s, err
	}
	if f.mode == "" {
		f.mode = p.settings.Mode
	}
	if s.mode, err = agent.ParseMode(f.mode); err != nil {
		return s, err
	}
	if f.cont {
		s.id, err = latest(ctx, p.store, p.root)
	}
	return s, err
}

// opened is a session ready to run.
type opened struct {
	*agent.Agent
	id       string
	language string
	log      *trace.Log
	warnings []string
}

func (o *opened) Close() error {
	o.Agent.Close()
	return o.log.Close()
}

func (p *place) open(ctx context.Context, s start) (*opened, error) {
	if s.id == "" {
		if s.language == "" {
			s.language = p.settings.Language
		}
		s.id = newSession(p.root, s.language)
	} else {
		if own := sessionLanguage(s.id); s.language == "" {
			s.language = own
		} else if s.language != own {
			return nil, fmt.Errorf("session %s is in %s and stays so; start a new one for %s", s.id, own, s.language)
		}
		// A mistyped id must not quietly start an empty session.
		ok, err := p.store.Exists(ctx, s.id)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("no session %s", s.id)
		}
	}
	log, err := trace.Open(filepath.Join(p.home, "traces"), s.id, nil)
	if err != nil {
		return nil, err
	}
	a, warnings, err := agent.New(agent.Config{
		Root: p.root, Home: p.home, SessionID: s.id, Store: p.store, Model: s.model, Mode: s.mode, Language: s.language,
		AllowCommands: p.settings.AllowCommands,
		Attended:      s.attended,
		Trace:         log, MaxSteps: s.maxSteps,
		AskTokens: p.settings.AskTokens, MaxTokens: s.maxTokens,
	})
	if err != nil {
		log.Close()
		return nil, err
	}
	return &opened{Agent: a, id: s.id, language: s.language, log: log, warnings: warnings}, nil
}

func run(ctx context.Context, f runFlags, message string, e env) (code int, err error) {
	p, err := openPlace(f.cwd, e)
	if err != nil {
		return exitFailed, err
	}
	defer p.store.Close()
	s, err := p.flags(ctx, f, e)
	if err != nil {
		return exitFailed, err
	}
	// --json is for a program, and a program has no y key.
	s.attended = e.terminal && !f.asJSON
	o, err := p.open(ctx, s)
	if err != nil {
		return exitFailed, err
	}
	defer func() {
		if cerr := o.Close(); cerr != nil {
			fmt.Fprintln(e.err, "codeit:", cerr)
		}
	}()
	for _, w := range append(p.warnings, o.warnings...) {
		fmt.Fprintln(e.err, "codeit:", w)
	}
	outside := herdr.New(e.getenv)
	defer outside.Close()
	outside.Session(o.id)
	outside.Report(herdr.Working, "")
	e.waiting = func(question string) {
		if question == "" {
			outside.Report(herdr.Working, "")
			return
		}
		outside.Report(herdr.Blocked, question)
	}
	msgs, err := o.Run(ctx, message)
	if err != nil {
		return exitFailed, err
	}
	var done agent.Done
	if f.asJSON {
		done = showJSON(msgs, e.out)
	} else {
		done = showText(ctx, msgs, e, o.id)
	}
	switch {
	case ctx.Err() != nil:
		return exitStopped, errors.New("stopped; --continue picks the session up")
	case errors.Is(done.Err, agent.ErrStopped):
		return exitStopped, errors.New("stopped; --continue picks the session up")
	case errors.Is(done.Err, agent.ErrMaxTokens):
		return exitMaxSteps, fmt.Errorf("%w; --continue goes on", done.Err)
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

func newSession(root, language string) string {
	var b [3]byte
	_, _ = rand.Read(b[:]) // never fails since Go 1.24
	return workspacePrefix(root) + time.Now().Format("20060102-150405") + "-" + hex.EncodeToString(b[:]) + map[string]string{agent.Python: pythonSuffix}[language]
}

// pythonSuffix ends the id of a session in Python. The database has no column
// for the language either, and a session cannot go on in another one.
const pythonSuffix = "-py"

func sessionLanguage(id string) string {
	if strings.HasSuffix(id, pythonSuffix) {
		return agent.Python
	}
	return agent.JavaScript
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
