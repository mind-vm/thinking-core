package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mind-vm/thinking-core/sandbox"
)

// Mode is how much the agent may do without asking.
type Mode string

const (
	// ModeAsk asks before every change and every command.
	ModeAsk Mode = "ask"
	// ModeAutoEdit changes files on its own and asks before commands.
	ModeAutoEdit Mode = "auto-edit"
	// ModeAuto asks only about what guarded names.
	ModeAuto Mode = "auto"
	// ModePlan reads and changes nothing.
	ModePlan Mode = "plan"
)

// ParseMode reads a mode's name.
func ParseMode(s string) (Mode, error) {
	switch m := Mode(s); m {
	case ModeAsk, ModeAutoEdit, ModeAuto, ModePlan:
		return m, nil
	}
	return "", fmt.Errorf("mode %q: want ask, auto-edit, auto or plan", s)
}

// policy decides by the mode the agent is in when the call is made, so a
// switch takes effect in the middle of a run.
type policy struct {
	mode func() Mode
	base sandbox.DefaultPolicy
}

func (p policy) Decide(ctx context.Context, c sandbox.Call) sandbox.Decision {
	switch p.mode() {
	case ModePlan:
		if c.Class == sandbox.Write || c.Class == sandbox.Irreversible {
			return sandbox.Deny("this run only plans: it reads and changes nothing. Read what you need and answer with the plan.")
		}
	case ModeAutoEdit:
		if c.Name == "writeFile" || c.Name == "editFile" {
			return sandbox.Allow()
		}
	case ModeAuto:
		if why := guarded(c); why != "" {
			return sandbox.Approve(why)
		}
		if c.Class == sandbox.Write || c.Class == sandbox.Irreversible {
			return sandbox.Allow()
		}
	}
	return p.base.Decide(ctx, c)
}

// guarded names the commands auto mode still asks about: the ones whose
// damage a git checkout does not repair. It catches a model's bad idea, not
// an attacker: `python -c` can do all of this and more.
func guarded(c sandbox.Call) string {
	if c.Name != "exec" {
		return ""
	}
	argv := argvOf(c)
	if len(argv) == 0 {
		// The shell string form, which cannot be judged by its first word.
		return "a shell command needs a yes; pass argv as an array instead."
	}
	name := filepath.Base(argv[0])
	args := argv[1:]
	switch name {
	case "sudo", "doas", "dd", "mkfs", "shutdown", "reboot":
		return name + " needs a yes in every mode."
	case "sh", "bash", "zsh":
		return "a shell needs a yes in every mode; call the command itself."
	case "rm":
		if slices.ContainsFunc(args, func(a string) bool {
			return a == "--recursive" || strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsAny(a, "rR")
		}) {
			return "rm of a whole directory needs a yes; name the files instead."
		}
	case "git":
		return guardedGit(args)
	}
	return ""
}

func guardedGit(args []string) string {
	// Options before the subcommand: `git -C dir push`.
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		if args[0] == "-C" || args[0] == "-c" {
			args = args[1:]
		}
		if len(args) > 0 {
			args = args[1:]
		}
	}
	if len(args) == 0 {
		return ""
	}
	switch sub := args[0]; {
	case sub == "push", sub == "clean",
		sub == "reset" && slices.Contains(args, "--hard"),
		// These two drop uncommitted work without a trace.
		sub == "checkout" && slices.Contains(args, "--"),
		sub == "restore",
		sub == "branch" && slices.Contains(args, "-D"):
		return "git " + sub + " like this cannot be undone and needs a yes."
	}
	return ""
}

func argvOf(c sandbox.Call) []string {
	list, _ := c.Arg(0).([]any)
	out := make([]string, 0, len(list))
	for _, v := range list {
		out = append(out, fmt.Sprint(v))
	}
	return out
}
