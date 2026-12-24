package ext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/mind-vm/goja"

	"github.com/mind-vm/thinking-core/sandbox"
)

// ExecOptions tunes ExecPack. The zero value is usable.
type ExecOptions struct {
	// Timeout is the default wall-clock cap on one command. Zero uses
	// 30s. A script may ask for less, and for more up to MaxTimeout.
	Timeout time.Duration

	// MaxTimeout is the ceiling a script cannot raise its own timeout
	// past. Zero uses 2 minutes.
	//
	// This bound is load-bearing in a way the sandbox's own execution
	// timeout is not: that one works by interrupting the JS runtime,
	// and a runtime blocked inside a Go call is not running JS to
	// interrupt. While a command runs, this is the only thing bounding
	// the turn.
	MaxTimeout time.Duration

	// MaxOutputBytes caps how much of each of stdout and stderr is kept.
	// Zero uses 64 KiB. Output past the cap is still READ and discarded
	// — a command whose pipe fills up blocks forever, so the choice is
	// between draining it and hanging.
	MaxOutputBytes int

	// PassEnv names environment variables the child inherits. Nil uses
	// baseEnvPassthrough.
	//
	// An allowlist, never a denylist: the agent's own credentials are in
	// this process's environment, and a list of things to strip is a
	// list someone has to remember to update. Anything not named here
	// simply is not there.
	PassEnv []string

	// Env is extra variables to set, applied after PassEnv.
	Env map[string]string

	// AllowShell permits the string form of exec(), which runs through
	// `sh -c`. Off by default: a shell turns a model-authored string
	// into an injection surface, and argv covers most of what an agent
	// actually needs.
	AllowShell bool
}

// baseEnvPassthrough is what a command inherits by default: enough for
// a compiler or version-control tool to behave normally, and nothing
// that carries a credential.
var baseEnvPassthrough = []string{
	"PATH", "HOME", "TMPDIR", "TMP", "TEMP",
	"LANG", "LC_ALL", "LC_CTYPE", "TZ",
	"USER", "LOGNAME", "SHELL", "TERM",
}

func (o ExecOptions) timeout() time.Duration {
	if o.Timeout <= 0 {
		return 30 * time.Second
	}
	return o.Timeout
}

func (o ExecOptions) maxTimeout() time.Duration {
	if o.MaxTimeout <= 0 {
		return 2 * time.Minute
	}
	return o.MaxTimeout
}

func (o ExecOptions) maxOutput() int {
	if o.MaxOutputBytes <= 0 {
		return 64 << 10
	}
	return o.MaxOutputBytes
}

func (o ExecOptions) passEnv() []string {
	if o.PassEnv == nil {
		return baseEnvPassthrough
	}
	return o.PassEnv
}

// ExecPack exposes exec(): run a command and get back its output and
// exit status.
//
// root gives cwd a default and a meaning — a relative cwd is resolved
// inside it. That is an ergonomic boundary, NOT a security one, and the
// distinction matters: a command runs with the full privileges of the
// user running the agent, and nothing here stops it reading or writing
// anywhere that user can. The confinement WorkspacePack gets from
// os.Root has no equivalent once another program is executing. What
// bounds this primitive is the policy check on every call, the approval
// prompt behind it, and the caller's judgement about which commands to
// allow.
func ExecPack(ctx context.Context, root *os.Root, opts ExecOptions) sandbox.Pack {
	x := &execer{ctx: ctx, root: root, opts: opts}

	shellNote := ""
	if opts.AllowShell {
		shellNote = "\n/** Passing a string runs it through the shell. */\ndeclare function exec(command: string, opts?: object): { stdout: string; stderr: string; code: number; timedOut: boolean };"
	}

	return sandbox.Pack{
		Name:        "exec",
		Description: "Run a command and read its output — exec(argv)",
		Prompt: `// --- Commands ---
/** Run a command. Pass argv as an ARRAY — there is no shell, so no quoting, pipes or globs.
 *  A non-zero exit is returned, not thrown: check .code. Needs permission per command. */
declare function exec(argv: string[], opts?: {
    cwd?: string;        // relative to the project root
    timeoutMs?: number;  // default 30000
    input?: string;      // written to the command's stdin
    env?: Record<string, string>;
}): { stdout: string; stderr: string; code: number; timedOut: boolean };` + shellNote,
		HelpEntries: map[string]string{
			"exec": `exec(argv, opts?) — Run a command and return {stdout, stderr, code, timedOut}.
  argv is an ARRAY: exec(["go", "test", "./..."]). There is no shell, so
  pipes, globs, redirection and quoting do not apply — build the arguments
  yourself. A non-zero exit is a RESULT, not an error: read .code rather
  than wrapping the call in try/catch. Output is capped and the tail is
  dropped, with a marker saying so. The command needs permission the first
  time this session runs it.
  Example: const r = exec(["go", "test", "./..."]); if (r.code !== 0) log(r.stderr);`,
		},
		Funcs: []sandbox.FuncSpec{{
			Name:  "exec",
			Class: sandbox.Irreversible,
			// What a command prints depends on the machine and the files it
			// runs against; no pack default would be true to anything.
			NoSimulation: "a command's output and effect depend on the host; the scenario answers exec",
			// The policy sees the basename, so a deployment can allow "go"
			// without allowing everything; the person is asked about the
			// FULL command, because the arguments are most of what there is
			// to judge.
			Targets: func(args []any) []string {
				argv, display, err := x.resolveCommand(argAt(args, 0))
				if err != nil {
					return nil
				}
				return []string{filepath.Base(argv[0]), display}
			},
			Validate: func(c sandbox.Call) error {
				if _, _, err := x.resolveCommand(c.Arg(0)); err != nil {
					return fmt.Errorf("exec: %v", err)
				}
				// Simulated, the cwd is checked for shape only: Stat on the real
				// root would make the verdict depend on the machine, and a
				// scenario on a laptop and in CI must agree.
				if _, err := x.resolveDir(optString(c.Map(1), "cwd"), c.Simulated() != nil); err != nil {
					return fmt.Errorf("exec: %v", err)
				}
				return nil
			},
			Ask:      func(c sandbox.Call) string { return "Allow the agent to run: " + execDisplay(c) + execOptions(c) },
			GrantKey: execKey,
			Handler: func(c sandbox.Call) (any, error) {
				return x.exec(c.Arg(0), c.Map(1)), nil
			},
		}},
		Install: func(sb *sandbox.Sandbox) { x.rt, x.sb = sb.Runtime(), sb },
	}
}

func execDisplay(c sandbox.Call) string {
	if len(c.Targets) < 2 {
		return ""
	}
	return c.Targets[1]
}

// execKey is what one yes covers: this command with these options. Joined by
// spaces, ["rm", "a b"] and ["rm", "a", "b"] read the same, so an argv whose
// edges the spaces hide is keyed as written.
func execKey(c sandbox.Call) string {
	key := execDisplay(c)
	argv, _ := c.Arg(0).([]any)
	for _, a := range argv {
		if s, _ := a.(string); s == "" || strings.ContainsFunc(s, unicode.IsSpace) {
			b, err := json.Marshal(argv)
			if err == nil {
				key = string(b)
			}
			break
		}
	}
	return key + execOptions(c)
}

// execOptions is the part of a call's options that decides what the command
// does, empty for a call without any. The person has to see it and a grant
// has to cover it: `go test` with another PATH, directory or input is not the
// command an earlier yes was for. timeoutMs only decides when it is stopped.
func execOptions(c sandbox.Call) string {
	opts := map[string]any{}
	for _, name := range []string{"cwd", "env", "input"} {
		switch v := c.Map(1)[name].(type) {
		case nil:
		case string:
			if v != "" {
				opts[name] = v
			}
		case map[string]any:
			if len(v) > 0 {
				opts[name] = v
			}
		default:
			opts[name] = v
		}
	}
	if len(opts) == 0 {
		return ""
	}
	var b strings.Builder
	enc := json.NewEncoder(&b) // sorts keys, so one set of options is one key
	enc.SetEscapeHTML(false)
	if err := enc.Encode(opts); err != nil {
		return fmt.Sprintf(" with %v", opts)
	}
	return " with " + strings.TrimSpace(b.String())
}

type execer struct {
	ctx  context.Context
	root *os.Root
	opts ExecOptions
	rt   *goja.Runtime
	sb   *sandbox.Sandbox
}

func (x *execer) throw(format string, args ...any) {
	panic(x.rt.NewGoError(fmt.Errorf(format, args...)))
}

// exec is the JS entry point. command is an argv array, or a string
// when the shell is allowed.
func (x *execer) exec(command any, opts map[string]any) map[string]any {
	argv, display, err := x.resolveCommand(command)
	if err != nil {
		x.throw("exec: %v", err)
	}

	dir, err := x.resolveDir(optString(opts, "cwd"), false)
	if err != nil {
		x.throw("exec: %v", err)
	}

	timeout := x.opts.timeout()
	if ms := optInt(opts, "timeoutMs"); ms > 0 {
		timeout = time.Duration(ms) * time.Millisecond
	}
	if max := x.opts.maxTimeout(); timeout > max {
		timeout = max
	}

	x.sb.Emit(sandbox.Event{Kind: sandbox.EventExec, Summary: "exec: " + display})
	result := x.run(argv, dir, timeout, optString(opts, "input"), stringMap(opts["env"]))

	summary := fmt.Sprintf("exec: %s → exit %v", display, result["code"])
	if result["timedOut"] == true {
		summary = fmt.Sprintf("exec: %s → timed out after %s", display, timeout)
	}
	x.sb.Emit(sandbox.Event{Kind: sandbox.EventExecResult, Summary: summary})
	return result
}

// resolveCommand turns the JS argument into an argv, plus a
// human-readable rendering for prompts and the trace.
func (x *execer) resolveCommand(command any) (argv []string, display string, err error) {
	if command == nil {
		return nil, "", errors.New("a command is required")
	}

	switch v := command.(type) {
	case []any:
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, "", fmt.Errorf("every argument must be a string, got %T", item)
			}
			argv = append(argv, s)
		}
	case []string:
		argv = v
	case string:
		if !x.opts.AllowShell {
			return nil, "", fmt.Errorf("pass argv as an array — exec([%q]) — rather than one string; there is no shell", v)
		}
		return []string{"sh", "-c", v}, v, nil
	default:
		return nil, "", fmt.Errorf("the command must be an array of strings, got %T", v)
	}

	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return nil, "", errors.New("the command is empty")
	}
	return argv, strings.Join(argv, " "), nil
}

// resolveDir settles the working directory. A relative cwd is resolved
// inside the root and must exist there — which catches a mistyped path,
// and is not pretending to confine the command itself.
func (x *execer) resolveDir(cwd string, simulated bool) (string, error) {
	if x.root == nil {
		if cwd != "" {
			return "", errors.New("no project directory is configured, so cwd cannot be resolved")
		}
		return "", nil
	}
	if strings.TrimSpace(cwd) == "" {
		return x.root.Name(), nil
	}
	if strings.HasPrefix(cwd, "/") {
		return "", fmt.Errorf("cwd %q is absolute; it is resolved inside the project root", cwd)
	}
	clean := filepath.Clean(cwd)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("cwd %q leaves the project root", cwd)
	}
	if simulated {
		return "", nil
	}
	info, err := x.root.Stat(clean)
	if err != nil {
		return "", fmt.Errorf("cwd: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("cwd %q is not a directory", cwd)
	}
	return filepath.Join(x.root.Name(), clean), nil
}

// buildEnv assembles the child's environment from the allowlist plus
// any explicit additions.
func (x *execer) buildEnv(extra map[string]string) []string {
	env := make([]string, 0, len(x.opts.passEnv())+len(x.opts.Env)+len(extra))
	for _, name := range x.opts.passEnv() {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	for k, v := range x.opts.Env {
		env = append(env, k+"="+v)
	}
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}

func stringMap(v any) map[string]string {
	raw, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(raw))
	for k, val := range raw {
		if s, ok := val.(string); ok {
			out[k] = s
		}
	}
	return out
}
