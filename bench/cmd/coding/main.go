// Command coding runs the coding bench: the agentloop CLI on tasks whose
// tests fail. See bench/coding and bench/coding/README.md.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/mind-vm/thinking-core/bench/coding"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "coding:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		agent    = flag.String("agent", "agentloop", "the agentloop binary to drive")
		tasksDir = flag.String("tasks", "bench/coding/tasks", "directory of tasks (bench.json dirs or Exercism exercises, e.g. polyglot-benchmark/go/exercises/practice)")
		only     = flag.String("only", "", "comma-separated task ids to run, or @FILE with one per line (default: all)")
		replies  = flag.String("replies", "", "an earlier -out: judge its recorded replies with this build's parser and adapter, then exit")
		models   = flag.String("models", os.Getenv("OPENAI_CHAT_MODEL"), "comma-separated models")
		reps     = flag.Int("reps", 1, "runs per (task, model)")
		out      = flag.String("out", "", "result directory (default: bench-results/coding-<time>)")
		replay   = flag.String("replay", "", "an earlier -out: answer every run from its tapes, with no provider")
		baseURL  = flag.String("base-url", os.Getenv("OPENAI_BASE_URL"), "OpenAI-wire endpoint")
		keyEnv   = flag.String("key-env", "OPENAI_API_KEY", "environment variable holding the provider key")
		timeout  = flag.Duration("timeout", 10*time.Minute, "cap per agent run")
		parallel = flag.Int("parallel", 1, "runs at once")
		traces   = flag.String("traces", "", "an earlier -out: write its unsolved runs as Markdown and an index, failures.md, then exit")
		list     = flag.Bool("list", false, "list the tasks and exit")
	)
	flag.Parse()

	if *replies != "" {
		rs, err := coding.Replies(*replies)
		if err != nil {
			return err
		}
		coding.WriteReplies(os.Stdout, rs)
		return nil
	}

	if *traces != "" {
		n, err := coding.WriteTraces(*traces)
		if err == nil {
			fmt.Fprintf(os.Stderr, "wrote %d traces, index: %s\n", n, filepath.Join(*traces, "failures.md"))
		}
		return err
	}

	tasks, err := coding.LoadTasks(*tasksDir)
	if err != nil {
		return err
	}
	if *only != "" {
		want := map[string]bool{}
		ids, err := taskIDs(*only)
		if err != nil {
			return err
		}
		for _, id := range ids {
			want[id] = true
		}
		var picked []coding.Task
		for _, t := range tasks {
			if want[t.ID] {
				picked = append(picked, t)
				delete(want, t.ID)
			}
		}
		if len(want) > 0 {
			return fmt.Errorf("-only names tasks that do not exist: %v", keys(want))
		}
		tasks = picked
	}
	if *list {
		for _, t := range tasks {
			fmt.Printf("%s\t%s\n", t.ID, firstLine(t.Prompt))
		}
		return nil
	}
	if *models == "" {
		return fmt.Errorf("no -models (and no $OPENAI_CHAT_MODEL)")
	}
	if *out == "" {
		*out = filepath.Join("bench-results", "coding-"+time.Now().Format("20060102-150405"))
	}

	cfg := coding.Config{
		Agent: *agent, Reps: *reps, Out: *out, Replay: *replay,
		Timeout: *timeout, Parallel: *parallel,
	}
	for _, m := range strings.Split(*models, ",") {
		cfg.Models = append(cfg.Models, strings.TrimSpace(m))
	}
	// A replay talks to no provider, so it gets no key: a run that tried
	// to reach one anyway fails instead of quietly spending money.
	if *replay == "" {
		key := os.Getenv(*keyEnv)
		if key == "" {
			return fmt.Errorf("$%s is empty", *keyEnv)
		}
		cfg.Env = append(cfg.Env, "OPENAI_API_KEY="+key)
		if *baseURL != "" {
			cfg.Env = append(cfg.Env, "OPENAI_BASE_URL="+*baseURL)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	fmt.Fprintf(os.Stderr, "%d tasks × %d models × %d reps → %s\n", len(tasks), len(cfg.Models), cfg.Reps, cfg.Out)
	results, runErr := coding.Run(ctx, cfg, tasks, func(r coding.Result) {
		mark := "✗"
		if r.Solved {
			mark = "✓"
		}
		fmt.Fprintf(os.Stderr, "%s %s %s #%d  status=%s calls=%d %.0fs %s\n", mark, r.Model, r.Task, r.Rep, r.Status, r.Calls, float64(r.WallMS)/1000, clip(r.Error, 120))
	})
	f, err := os.Create(filepath.Join(cfg.Out, "summary.md"))
	if err != nil {
		return err
	}
	defer f.Close()
	title := "Coding bench"
	if *replay != "" {
		title += " (replay of " + *replay + ")"
	}
	if err := coding.WriteSummary(f, title, results); err != nil {
		return err
	}
	if _, err := coding.WriteTraces(cfg.Out); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "wrote", filepath.Join(cfg.Out, "summary.md"), "and failures.md")
	return runErr
}

// taskIDs reads -only: a comma-separated list, or @FILE with one id per line
// and # comments, so a named set can say why each task is in it.
func taskIDs(v string) ([]string, error) {
	sep := ","
	if name, ok := strings.CutPrefix(v, "@"); ok {
		data, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		v, sep = string(data), "\n"
	}
	var ids []string
	for _, id := range strings.Split(v, sep) {
		id, _, _ = strings.Cut(id, "#")
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func keys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(strings.TrimLeft(l, "# ")); l != "" {
			return clip(l, 80)
		}
	}
	return ""
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
