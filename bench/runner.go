package bench

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mind-vm/thinking-core/bench/trace"
)

// Result is one (task, agent, model, repetition) measurement — one JSONL
// line.
type Result struct {
	Task             string `json:"task"`
	Agent            string `json:"agent"`
	Model            string `json:"model"`
	Rep              int    `json:"rep"`
	Seed             uint64 `json:"seed"`
	Correct          bool   `json:"correct"`
	CheckDetail      string `json:"check_detail,omitempty"`
	Turns            int    `json:"turns"`
	ToolCalls        int    `json:"tool_calls"`
	PromptTokens     int    `json:"prompt_tokens"`
	CompletionTokens int    `json:"completion_tokens"`
	WallMS           int64  `json:"wall_ms"`
	Error            string `json:"error,omitempty"`
	Answer           string `json:"answer,omitempty"`
	// Trace is the run's full record, relative to Plan.Traces.
	Trace string `json:"trace,omitempty"`
}

// Plan is one benchmark run: every agent on every task for every model,
// Reps times.
type Plan struct {
	Data   *Data
	Tasks  []Task
	Agents []Agent
	Models []string
	Reps   int
	// Parallel is how many runs are in flight at once; <= 1 is serial.
	Parallel int
	// OnResult, when set, sees each result as it completes, in completion
	// order (the slice Run returns is in plan order).
	OnResult func(Result)
	// Traces is where each run's requests and replies go, complete, one
	// .jsonl per run, plus a .md for each run that was not right. The agents'
	// HTTPClient has to use a trace.Transport. Empty keeps none.
	Traces string
}

// Run executes the plan. Agents are interleaved within each repetition
// rather than run in blocks, so a provider that gets slower or flakier
// over the run affects both sides alike.
func (p Plan) Run(ctx context.Context) []Result {
	type job struct {
		i     int
		task  Task
		agent Agent
		model string
		rep   int
	}
	var jobs []job
	for _, m := range p.Models {
		for _, t := range p.Tasks {
			for r := 1; r <= max(p.Reps, 1); r++ {
				for _, a := range p.Agents {
					jobs = append(jobs, job{len(jobs), t, a, m, r})
				}
			}
		}
	}
	results := make([]Result, len(jobs))
	sem := make(chan struct{}, max(p.Parallel, 1))
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, j := range jobs {
		if ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			r := p.one(ctx, j.task, j.agent, j.model, j.rep)
			results[j.i] = r
			if p.OnResult != nil {
				mu.Lock()
				p.OnResult(r)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	out := results[:0]
	for _, r := range results {
		if r.Task != "" {
			out = append(out, r)
		}
	}
	return out
}

func (p Plan) one(ctx context.Context, t Task, a Agent, model string, rep int) Result {
	start := time.Now()
	rec := &trace.Recorder{}
	o := a.Run(trace.With(ctx, rec), model, p.Data, t)
	r := Result{
		Task: t.ID, Agent: a.Name(), Model: model, Rep: rep, Seed: p.Data.Seed,
		Turns: o.Turns, ToolCalls: o.ToolCalls,
		PromptTokens: o.PromptTokens, CompletionTokens: o.CompletionTokens,
		WallMS: time.Since(start).Milliseconds(),
		Answer: clip(o.Final, 2000),
	}
	if o.Err != nil {
		r.Error = clip(o.Err.Error(), 500)
	}
	// A run that errored can still have answered (a turn cap hit after
	// answer, say); the answer is what is scored, the error is reported.
	r.Correct, r.CheckDetail = t.Check(o.Final)
	if p.Traces != "" {
		if err := p.writeTrace(&r, t, o, rec.Calls()); err != nil {
			// The run was paid for and is scored; say its trace is missing.
			r.Error = strings.TrimPrefix(r.Error+"; trace: "+err.Error(), "; ")
		}
	}
	return r
}

func (p Plan) writeTrace(r *Result, t Task, o Outcome, calls []trace.Call) error {
	name := filepath.Join(strings.NewReplacer("/", "_", ":", "_").Replace(r.Model), fmt.Sprintf("%s-%s-%d", r.Task, r.Agent, r.Rep))
	r.Trace = name + ".jsonl"
	if err := os.MkdirAll(filepath.Dir(filepath.Join(p.Traces, name)), 0o755); err != nil {
		return err
	}
	var b bytes.Buffer
	if err := trace.WriteJSONL(&b, calls); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(p.Traces, r.Trace), b.Bytes(), 0o644); err != nil {
		return err
	}
	if r.Correct {
		return nil
	}
	want, _ := json.Marshal(t.Expected)
	b.Reset()
	if err := trace.WriteMarkdown(&b, fmt.Sprintf("%s, %s, %s, run %d", r.Task, r.Agent, r.Model, r.Rep), []trace.Field{
		{Name: "What was wrong", Value: r.CheckDetail}, {Name: "Error", Value: r.Error},
		{Name: "Expected", Value: string(want)}, {Name: "Answered", Value: o.Final},
	}, calls); err != nil {
		return err
	}
	r.Trace = name + ".md"
	return os.WriteFile(filepath.Join(p.Traces, r.Trace), b.Bytes(), 0o644)
}

// WriteFailures lists every run that was not right with a link to its trace,
// the same wrong answers together: many models failing alike points at the
// prompt or the tools, one failing alone at the model.
func WriteFailures(w io.Writer, dir string, results []Result) error {
	bad := filter(results, func(r Result) bool { return !r.Correct })
	sort.SliceStable(bad, func(i, j int) bool {
		a, b := bad[i], bad[j]
		if a.Task != b.Task {
			return a.Task < b.Task
		}
		return a.Answer < b.Answer
	})
	var b strings.Builder
	fmt.Fprintf(&b, "# Failed runs: %d of %d\n\n| task | what was wrong | agent | model | turns | trace |\n|---|---|---|---|---:|---|\n", len(bad), len(results))
	for _, r := range bad {
		why := r.CheckDetail
		if r.Error != "" {
			why = r.Error
		}
		why = strings.NewReplacer("|", "\\|", "\n", " ").Replace(clip(why, 160))
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %d | [%s](%s) |\n", r.Task, why, r.Agent, r.Model, r.Turns, "run "+fmt.Sprint(r.Rep), path.Join(dir, filepath.ToSlash(r.Trace)))
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// WriteJSONL writes one result per line.
func WriteJSONL(w io.Writer, results []Result) error {
	enc := json.NewEncoder(w)
	for _, r := range results {
		if err := enc.Encode(r); err != nil {
			return err
		}
	}
	return nil
}
