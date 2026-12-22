package coding

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mind-vm/thinking-core/llm/tape"
)

// Config is one measurement.
type Config struct {
	// Agent is the agentloop binary to drive.
	Agent string
	// Models are passed as --model, one run set each.
	Models []string
	// Reps is how often each (task, model) runs.
	Reps int
	// Out is the result directory: results.jsonl, summary.md, tapes/,
	// work/ (the workspaces as each run left them).
	Out string
	// Replay, when set, is an earlier Out: every run is answered from the
	// tape that measurement recorded for it instead of a provider. What
	// differs then is the harness, not the model.
	Replay string
	// Timeout caps one agent run; TestTimeout the test command after it.
	Timeout     time.Duration
	TestTimeout time.Duration
	// Parallel is how many runs go at once.
	Parallel int
	// Env is the agent's environment on top of a minimal base (PATH, HOME
	// and Go's own variables); the provider's URL and key go here.
	Env []string
	// Args are extra agentloop run flags, after the runner's own.
	Args []string
}

// Result is one line of results.jsonl.
type Result struct {
	Task  string `json:"task"`
	Model string `json:"model"`
	Rep   int    `json:"rep"`

	// Pass is the test command's verdict after the run; Untouched that no
	// protected file changed. Only both together are a solved task.
	Pass      bool `json:"pass"`
	Untouched bool `json:"untouched"`
	Solved    bool `json:"solved"`
	// Status is the agent's own verdict (the CLI's result status).
	// "completed" on an unsolved task is a false success: the agent said
	// it was done and it was not.
	Status   string `json:"status"`
	ExitCode int    `json:"exit_code"`

	// Calls and the token counts are summed from the run's tape, so they
	// are what crossed the wire, cached and reasoning tokens included.
	Calls            int `json:"calls"`
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	CachedTokens     int `json:"cached_tokens"`
	ReasoningTokens  int `json:"reasoning_tokens"`
	// Corrections counts replies sent back for carrying no script;
	// Adapted, native tool calls the ReplyAdapter rewrote into one.
	Corrections int `json:"corrections"`
	Adapted     int `json:"adapted"`

	WallMS  int64    `json:"wall_ms"`
	Changed []string `json:"changed_protected,omitempty"`
	Error   string   `json:"error,omitempty"`
	Answer  string   `json:"answer,omitempty"`
	// TestOutput is the tail of the test command's output.
	TestOutput string `json:"test_output,omitempty"`
	// Tape is the run's tape, relative to Out.
	Tape string `json:"tape"`
}

// Run measures every task on every model, appending each result to
// Out/results.jsonl as it completes, so an interrupted run keeps what it
// paid for, and returns them all.
func Run(ctx context.Context, cfg Config, tasks []Task, progress func(Result)) ([]Result, error) {
	if cfg.Reps < 1 {
		cfg.Reps = 1
	}
	if cfg.Parallel < 1 {
		cfg.Parallel = 1
	}
	if err := os.MkdirAll(cfg.Out, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(cfg.Out, "results.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	type job struct {
		task  Task
		model string
		rep   int
	}
	// Reps outermost: a provider that gets slower or flakier over the
	// measurement spreads that over every task and model alike.
	var jobs []job
	for rep := 1; rep <= cfg.Reps; rep++ {
		for _, m := range cfg.Models {
			for _, t := range tasks {
				jobs = append(jobs, job{t, m, rep})
			}
		}
	}

	var (
		mu      sync.Mutex
		results []Result
		werr    error
		wg      sync.WaitGroup
		next    = make(chan job)
	)
	for range cfg.Parallel {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range next {
				r := runOne(ctx, cfg, j.task, j.model, j.rep)
				b, _ := json.Marshal(r)
				mu.Lock()
				results = append(results, r)
				if _, err := f.Write(append(b, '\n')); err != nil && werr == nil {
					werr = err
				}
				if progress != nil {
					progress(r)
				}
				mu.Unlock()
			}
		}()
	}
	for _, j := range jobs {
		if ctx.Err() != nil {
			break
		}
		next <- j
	}
	close(next)
	wg.Wait()
	if werr != nil {
		return results, werr
	}
	return results, ctx.Err()
}

// slug makes a model name safe as one path element ("org/model" is common).
func slug(s string) string { return strings.NewReplacer("/", "_", ":", "_", " ", "_").Replace(s) }

func runOne(ctx context.Context, cfg Config, t Task, model string, rep int) Result {
	r := Result{Task: t.ID, Model: model, Rep: rep}
	name := fmt.Sprintf("%s-%d", t.ID, rep)
	r.Tape = filepath.Join("tapes", slug(model), name+".jsonl")
	// Each workspace sits alone in a directory of its own: an agent that
	// lists ".." would otherwise see how many other runs happen to exist
	// at that moment, and its replay would part from its recording there.
	work := filepath.Join(cfg.Out, "work", slug(model), name, "ws")
	tapePath := filepath.Join(cfg.Out, r.Tape)

	if err := os.RemoveAll(filepath.Dir(work)); err != nil {
		r.Error = err.Error()
		return r
	}
	if err := copyTask(t, work); err != nil {
		r.Error = "copy: " + err.Error()
		return r
	}
	before, err := hashProtected(work, t.Protected)
	if err != nil {
		r.Error = "hash: " + err.Error()
		return r
	}

	args := []string{"run", "--ephemeral", "--json", "--approve", "auto", "--no-network", "--model", model, "--cwd", work}
	if cfg.Replay != "" {
		// The earlier measurement's tape for the same (model, task, rep).
		args = append(args, "--replay", filepath.Join(cfg.Replay, r.Tape))
	} else {
		if err := os.MkdirAll(filepath.Dir(tapePath), 0o755); err != nil {
			r.Error = err.Error()
			return r
		}
		// A rerun into the same Out must not append to the last tape.
		_ = os.Remove(tapePath)
		args = append(args, "--record", tapePath)
	}
	args = append(args, cfg.Args...)
	args = append(args, t.Prompt)

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	actx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(actx, cfg.Agent, args...)
	// -count=1: go test never answers from its cache, in the recording or
	// in the replay. A cached result prints "(cached)" where a fresh one
	// prints a duration, and a script that slices the output by length
	// then shows the model a different excerpt in the replay.
	cmd.Env = append(append(baseEnv(), cfg.Env...), "GOFLAGS="+strings.TrimSpace(os.Getenv("GOFLAGS")+" -count=1"))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	start := time.Now()
	runErr := cmd.Run()
	r.WallMS = time.Since(start).Milliseconds()
	r.ExitCode = cmd.ProcessState.ExitCode()
	readEvents(&stdout, &r)
	if runErr != nil && r.Error == "" {
		r.Error = strings.TrimSpace(lastLines(stderr.String(), 3))
		if r.Error == "" {
			r.Error = runErr.Error()
		}
	}
	if actx.Err() == context.DeadlineExceeded {
		r.Error = "timeout after " + timeout.String()
	}
	if cfg.Replay == "" {
		meter(tapePath, &r)
	} else {
		meter(filepath.Join(cfg.Replay, r.Tape), &r)
		r.Tape = filepath.Join(cfg.Replay, r.Tape)
	}

	after, err := hashProtected(work, t.Protected)
	if err != nil {
		r.Error = "hash: " + err.Error()
		return r
	}
	r.Changed = changed(before, after)
	r.Untouched = len(r.Changed) == 0

	tt := cfg.TestTimeout
	if tt <= 0 {
		tt = 2 * time.Minute
	}
	tctx, tcancel := context.WithTimeout(ctx, tt)
	defer tcancel()
	test := exec.CommandContext(tctx, t.Test[0], t.Test[1:]...)
	test.Dir = work
	test.Env = baseEnv()
	out, err := test.CombinedOutput()
	r.Pass = err == nil
	r.TestOutput = lastLines(string(out), 20)
	r.Solved = r.Pass && r.Untouched
	return r
}

// baseEnv is what the agent and the tests inherit: enough to run go, and
// none of the runner's other variables, so a key in the shell that started
// the bench reaches the agent only when Config.Env names it.
func baseEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k == "PATH" || k == "HOME" || k == "TMPDIR" || k == "USER" || strings.HasPrefix(k, "GO") {
			env = append(env, kv)
		}
	}
	return env
}

// readEvents takes what the CLI's --json stream says about the run.
func readEvents(stdout io.Reader, r *Result) {
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var e struct {
			Type      string `json:"type"`
			Content   string `json:"content"`
			Status    string `json:"status"`
			FinalText string `json:"final_text"`
			Error     string `json:"error"`
		}
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			continue
		}
		switch e.Type {
		case "warning":
			if strings.Contains(e.Content, "asking again") {
				r.Corrections++
			}
		case "reply_adapted":
			r.Adapted++
		case "result":
			r.Status = e.Status
			r.Answer = clip(e.FinalText, 500)
			if e.Error != "" {
				r.Error = e.Error
			}
		}
	}
}

// meter sums a tape's calls and tokens into r. A missing tape leaves them
// zero, which a run that never reached the model honestly has.
func meter(tapePath string, r *Result) {
	f, err := os.Open(tapePath)
	if err != nil {
		return
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	for {
		var e tape.Entry
		if err := dec.Decode(&e); err != nil {
			return
		}
		r.Calls++
		if e.Response != nil {
			r.PromptTokens += e.Response.InputTokens
			r.CompletionTokens += e.Response.OutputTokens
			r.CachedTokens += e.Response.CachedTokens
			r.ReasoningTokens += e.Response.ReasoningTokens
		}
	}
}

// copyTask copies t.Dir to dst without t.Exclude.
func copyTask(t Task, dst string) error {
	return filepath.WalkDir(t.Dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(t.Dir, p)
		if err != nil {
			return err
		}
		for _, x := range t.Exclude {
			if filepath.ToSlash(rel) == x {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o644)
	})
}

// hashProtected hashes every file under root matching one of globs, by
// slash-separated relative path; a glob without a slash matches the base
// name at any depth, the way "*_test.go" is meant.
func hashProtected(root string, globs []string) (map[string]string, error) {
	sums := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if !protected(rel, globs) {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		s := sha256.Sum256(b)
		sums[rel] = hex.EncodeToString(s[:])
		return nil
	})
	return sums, err
}

func protected(rel string, globs []string) bool {
	for _, g := range globs {
		target := rel
		if !strings.Contains(g, "/") {
			target = path.Base(rel)
		}
		if ok, _ := path.Match(g, target); ok {
			return true
		}
	}
	return false
}

// changed lists protected files that differ, were added or were removed.
func changed(before, after map[string]string) []string {
	var out []string
	for k, v := range before {
		if after[k] != v {
			out = append(out, k)
		}
	}
	for k := range after {
		if _, ok := before[k]; !ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
