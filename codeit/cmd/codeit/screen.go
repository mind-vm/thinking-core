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
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/mind-vm/thinking-core/codeit/config"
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
	o, err := open(ctx, f, e, true)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, o.Close()) }()
	history, err := o.store.Steps(ctx, o.id)
	if err != nil {
		return err
	}
	// Ends a run that is still going when the program has to leave at once.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	_, err = tea.NewProgram(tui.New(ctx, tui.Options{
		Session: o.Agent, Title: filepath.Base(o.root), History: history, Notes: o.warnings,
		Resolve: func(spec string) (config.Resolved, error) { return o.settings.Resolve(spec, e.getenv) },
		Git:     func() string { return gitLine(ctx, o.root) },
		Open:    openBrowser,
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
