package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/mind-vm/thinking-core/codeit/config"
	"github.com/mind-vm/thinking-core/codeit/herdr"
	"github.com/mind-vm/thinking-core/codeit/tui"
)

func screenCmd(ctx context.Context, args []string, e env) int {
	var f runFlags
	fs := flag.NewFlagSet("codeit", flag.ContinueOnError)
	fs.SetOutput(e.err)
	fs.Usage = func() { fmt.Fprint(e.err, usage, "\nFlags:\n"); fs.PrintDefaults() }
	f.bind(fs)
	if code, ok := parse(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 || !f.valid() || !e.terminal {
		fmt.Fprint(e.err, usage)
		return exitUsage
	}
	if err := screen(ctx, f, e); err != nil {
		fmt.Fprintln(e.err, "codeit:", err)
		return exitFailed
	}
	return exitOK
}

func screen(ctx context.Context, f runFlags, e env) (err error) {
	p, err := openPlace(f.cwd, e)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, p.store.Close()) }()
	first, err := p.flags(ctx, f, e)
	if err != nil {
		return err
	}
	first.attended = true
	// Ends a run that is still going when the program has to leave at once.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	outside := herdr.New(e.getenv)
	defer outside.Close()

	var mu sync.Mutex // the callbacks below run beside each other
	var o *opened     // the one on the screen
	defer func() {
		if o != nil {
			err = errors.Join(err, o.Close())
		}
	}()
	open := func(s start) (tui.Opened, error) {
		next, err := p.open(ctx, s)
		if err != nil {
			return tui.Opened{}, err
		}
		history, err := p.store.Steps(ctx, next.id)
		if err != nil {
			next.Close()
			return tui.Opened{}, err
		}
		notes := next.warnings
		if o != nil {
			if err := o.Close(); err != nil {
				notes = append(notes, err.Error())
			}
		}
		o = next
		outside.Session(next.id)
		return tui.Opened{Session: next.Agent, Language: next.language, History: history, Notes: notes}, nil
	}
	begin, err := open(first)
	if err != nil {
		return err
	}
	begin.Notes = append(slices.Clone(p.warnings), begin.Notes...)
	_, err = tea.NewProgram(tui.New(ctx, tui.Options{
		Opened: begin, Title: filepath.Base(p.root),
		OpenSession: func(id string) (tui.Opened, error) {
			// Model and mode are how the user works right now, not part of
			// what is left behind.
			mu.Lock()
			defer mu.Unlock()
			return open(start{id: id, model: o.Model(), mode: o.Mode(), maxSteps: f.maxSteps, maxTokens: f.maxTokens, attended: true})
		},
		Sessions: func() ([]tui.Stored, error) {
			mu.Lock()
			defer mu.Unlock()
			list, err := workspaceSessions(ctx, p.store, p.root)
			var out []tui.Stored
			for _, s := range list {
				if s.ID != o.id {
					out = append(out, tui.Stored{ID: s.ID, Updated: s.UpdatedAt, Opening: s.Opening})
				}
			}
			return out, err
		},
		Resolve: func(spec string) (config.Resolved, error) { return p.settings.Resolve(spec, e.getenv) },
		Git:     func() string { return gitLine(ctx, p.root) },
		Open:    openBrowser,
		State: func(s tui.State, waiting string) {
			outside.Report(map[tui.State]herdr.State{tui.Idle: herdr.Idle, tui.Working: herdr.Working, tui.Waiting: herdr.Blocked}[s], waiting)
		},
	}), tea.WithContext(ctx)).Run()
	if errors.Is(err, tea.ErrProgramKilled) && ctx.Err() != nil {
		err = nil // a signal, not a failure
	}
	fmt.Fprintf(e.err, "session %s\n", o.id)
	return err
}

// openBrowser hands an address to the system. Only web addresses: what the
// system opens for any other kind can be a program.
func openBrowser(address string) error {
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%q is no web address", address)
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u.String())
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u.String())
	default:
		cmd = exec.Command("xdg-open", u.String())
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// gitLine is the branch and how many files differ from it, empty where git
// has nothing to say.
func gitLine(ctx context.Context, root string) string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// No optional locks: the agent's own git commands must not find the
	// index locked by a status line.
	out, err := exec.CommandContext(ctx, "git", "--no-optional-locks", "-C", root, "status", "--porcelain", "--branch").Output()
	if err != nil {
		return ""
	}
	return parseGit(string(out))
}

func parseGit(status string) string {
	lines := strings.Split(strings.TrimRight(status, "\n"), "\n")
	branch := strings.TrimPrefix(strings.TrimPrefix(lines[0], "## "), "No commits yet on ")
	branch, _, _ = strings.Cut(branch, "...")
	if strings.HasPrefix(branch, "HEAD (no branch)") {
		branch = "detached"
	}
	if n := len(lines) - 1; n > 0 {
		return fmt.Sprintf("%s +%d", branch, n)
	}
	return branch
}
