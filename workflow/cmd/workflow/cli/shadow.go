package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

const shadowUsage = `usage: workflow shadow --tenant ID --scenario FILE [--definition FILE]
                       [--instance ID]... | [--since 24h|TIME [--until TIME] [--limit N]]
                       [--wait 60s] [--out FILE]

Replays real instances of a definition through a scenario with a shadow block,
on the real model and with the real reads the functions declared safe. Nothing
is written to the instances, approvals or outbox; what the run spends counts
against the tenant's shadow budget (workflow tenant shadow-budget).

The instances are named with --instance (up to 20) or taken from a window: the
newest top-level instances created between --since and --until (RFC 3339, or a
duration such as 24h meaning that long ago; --until defaults to now). With
neither, the scenario's own input is the one run.

The report is JSON on stdout, or in --out; one line per run goes to stderr. It
holds production data: it is kept for the retention period and may be read only
with the tenant token or the shadow role. --wait is how long to wait for the
runs (default 60s); the run goes on after, and is read with
GET /v1/shadow-runs/ID.

flags:
`

// runShadow starts a shadow run straight through the engine, like signal: the
// person at the terminal holds the database URL, which is more than the
// tenant token or shadow role the API route would ask for. A worker process
// with a model must be running; the command only queues and waits.
func runShadow(ctx context.Context, args []string, stdout, stderr io.Writer, opts Options) error {
	fs := newFlags("shadow", stderr)
	fs.Usage = func() { fmt.Fprint(stderr, shadowUsage); fs.PrintDefaults() }
	tenant := fs.String("tenant", "", "tenant id")
	scen := fs.String("scenario", "", "scenario file (YAML or JSON) with a shadow block")
	defFile := fs.String("definition", "", "definition JSON to replay as a draft instead of the published one")
	since := fs.String("since", "", "window start: RFC 3339 time, or a duration such as 24h ago")
	until := fs.String("until", "", "window end: RFC 3339 time or a duration ago (default now)")
	limit := fs.Int("limit", 0, "window: at most this many instances (default and cap 20)")
	waitFor := fs.Duration("wait", time.Minute, "how long to wait for the runs")
	out := fs.String("out", "", "write the JSON report here instead of stdout")
	var instances stringList
	fs.Var(&instances, "instance", "a real instance to replay (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	usage := errors.New(shadowUsage[:len(shadowUsage)-len("\nflags:\n")])
	if *tenant == "" || *scen == "" || fs.NArg() != 0 {
		return usage
	}
	if *limit != 0 && *since == "" {
		return errors.New("--limit needs --since: it bounds a window")
	}
	if len(instances) > 0 && (*since != "" || *until != "" || *limit != 0) {
		return errors.New("name instances or a window, not both")
	}

	raw, err := os.ReadFile(*scen)
	if err != nil {
		return err
	}
	sc, err := scenario.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", *scen, err)
	}
	req := workflow.ShadowRequest{Scenario: sc, Instances: instances}
	if *defFile != "" {
		d, err := readSimDefinition(*defFile)
		if err != nil {
			return err
		}
		req.Definition = &d
	}
	now := time.Now()
	if *since != "" || *until != "" {
		if *since == "" {
			return errors.New("--until needs --since")
		}
		w := &workflow.ShadowWindow{Limit: *limit}
		if w.Since, err = windowTime("--since", *since, now); err != nil {
			return err
		}
		w.Until = now
		if *until != "" {
			if w.Until, err = windowTime("--until", *until, now); err != nil {
				return err
			}
		}
		req.Window = w
	}

	eng, closeFn, err := adminEngineWith(ctx, opts)
	if err != nil {
		return err
	}
	defer closeFn()
	actor := workflow.Actor{Name: "cli", Admin: true}
	rec, err := eng.StartShadowRun(ctx, *tenant, actor, req)
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "shadow run %s queued: %d run(s); it expires %s\n", rec.ID, rec.Runs, rec.ExpiresAt.Format(time.RFC3339))

	deadline := time.Now().Add(*waitFor)
	for rec.Status != workflow.SimDone && rec.Status != workflow.SimFailed {
		if !time.Now().Add(250 * time.Millisecond).Before(deadline) {
			return fmt.Errorf("shadow run %s is %s (%d of %d runs finished) after %s; it goes on, read it with GET /v1/shadow-runs/%s",
				rec.ID, rec.Status, rec.FinishedRuns, rec.Runs, *waitFor, rec.ID)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		if rec, err = eng.ShadowRun(ctx, *tenant, actor, rec.ID); err != nil {
			return err
		}
	}
	if rec.Status == workflow.SimFailed || rec.Result == nil {
		return fmt.Errorf("shadow run %s failed: %s", rec.ID, rec.Failure)
	}

	failed := 0
	for _, r := range rec.Result.Runs {
		for _, l := range shadowRunLines(rec.Result.Scenario, r) {
			fmt.Fprintln(stderr, l)
		}
		if !r.Passed() {
			failed++
		}
	}
	fmt.Fprintf(stderr, "shadow run %s: spent %d micros on the model\n", rec.ID, rec.CostMicros)

	b, err := json.MarshalIndent(rec.Result, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if *out != "" {
		err = writePrivate(*out, b)
	} else {
		_, err = stdout.Write(b)
	}
	if err != nil {
		return err
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d runs failed", failed, len(rec.Result.Runs))
	}
	return nil
}

// shadowRunLines is the one place a run is written as text for the person at
// the terminal: the verdict line, what the run replayed, and one compact line
// of how it parted from that instance.
func shadowRunLines(name string, r scenario.Result) []string {
	lines := []string{runLine(name, r)}
	if r.Source != nil {
		lines = append(lines, fmt.Sprintf("  replayed instance %s (v%d, created %s)",
			r.Source.InstanceID, r.Source.Version, r.Source.CreatedAt.Format(time.RFC3339)))
	}
	if r.Diff != nil {
		lines = append(lines, "  "+diffLine(r.Diff))
	}
	return lines
}

// diffLine is the shadow diff in one line. It names only what the diff holds:
// whether the real instance's lists were clipped is not part of it.
func diffLine(d *scenario.ShadowDiff) string {
	parts := []string{"status " + d.Status.Real + " -> " + d.Status.Shadow}
	if d.Status.Real == d.Status.Shadow {
		parts[0] = "status " + d.Status.Real + " (same)"
	}
	switch {
	case d.FirstCallDifference != nil:
		c := d.FirstCallDifference
		parts = append(parts, fmt.Sprintf("calls differ at %d (real %s, shadow %s)", c.Index, callName(c.Real), callName(c.Shadow)))
	case d.CallsSame:
		parts = append(parts, "calls same")
	default:
		parts = append(parts, "calls differ")
	}
	if d.OutputSame != nil && !*d.OutputSame {
		parts = append(parts, "output differs")
	}
	if e := d.Effects; len(e.OnlyReal) == 0 && len(e.OnlyShadow) == 0 {
		parts = append(parts, "effects same")
	} else {
		parts = append(parts, fmt.Sprintf("effects only_real %d (%s), only_shadow %d (%s)",
			len(e.OnlyReal), effectNames(e.OnlyReal), len(e.OnlyShadow), effectNames(e.OnlyShadow)))
	}
	if d.Incomplete {
		parts = append(parts, "incomplete (the real instance had not ended)")
	}
	if len(d.Limited) > 0 {
		parts = append(parts, "compared only in part: "+strings.Join(d.Limited, ", "))
	}
	return "diff: " + strings.Join(parts, "; ")
}

// callName shows a side with no call at that position, which the diff leaves
// as an empty name, as a word rather than as nothing.
func callName(n string) string {
	if n == "" {
		return "none"
	}
	return n
}

func effectNames(es []scenario.RealEffect) string {
	names := make([]string, 0, len(es))
	for _, e := range es {
		names = append(names, e.Name)
	}
	if len(names) == 0 {
		return "-"
	}
	return strings.Join(names, ", ")
}

// windowTime reads an RFC 3339 time, or a duration meaning that long before
// now: "--since 24h" is what a person types.
func windowTime(flagName, v string, now time.Time) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t, nil
	}
	if d, err := time.ParseDuration(v); err == nil && d >= 0 {
		return now.Add(-d), nil
	}
	return time.Time{}, fmt.Errorf("%s: %q is neither an RFC 3339 time nor a duration such as 24h", flagName, v)
}

const shadowBudgetUsage = `usage: workflow tenant shadow-budget --tenant ID (--micros N | --clear)

Sets what the tenant's shadow runs may spend on a real model each calendar
month, in micros. A tenant with no budget cannot start a shadow run: unset is
not unlimited. What a run spent is counted when it is made and stays counted
when its report expires.`

func runShadowBudget(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlags("tenant shadow-budget", stderr)
	tenant := fs.String("tenant", "", "tenant id")
	micros := fs.Int64("micros", -1, "monthly budget in micros")
	clear := fs.Bool("clear", false, "remove the budget")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *tenant == "" || fs.NArg() != 0 || *clear == (*micros >= 0) {
		return errors.New(shadowBudgetUsage)
	}
	eng, closeFn, err := adminEngine(ctx)
	if err != nil {
		return err
	}
	defer closeFn()
	if *clear {
		if err := eng.SetShadowBudget(ctx, *tenant, nil); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "shadow budget of tenant %s cleared: its shadow runs are refused\n", *tenant)
		return nil
	}
	if err := eng.SetShadowBudget(ctx, *tenant, micros); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "shadow budget of tenant %s is %d micros a month\n", *tenant, *micros)
	return nil
}

const probeBudgetUsage = `usage: workflow tenant probe-budget --tenant ID (--micros N | --clear)

Sets what the tenant's model probes may spend on a real model each calendar
month, in micros. It is a budget of its own, apart from the shadow budget: a CI
loop of probes cannot use up what the checks before go-live were given. A
tenant with no probe budget cannot start a probe through the server: unset is
not unlimited. What a probe spent is counted when it is made.`

func runProbeBudget(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlags("tenant probe-budget", stderr)
	tenant := fs.String("tenant", "", "tenant id")
	micros := fs.Int64("micros", -1, "monthly budget in micros")
	clear := fs.Bool("clear", false, "remove the budget")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *tenant == "" || fs.NArg() != 0 || *clear == (*micros >= 0) {
		return errors.New(probeBudgetUsage)
	}
	eng, closeFn, err := adminEngine(ctx)
	if err != nil {
		return err
	}
	defer closeFn()
	if *clear {
		if err := eng.SetProbeBudget(ctx, *tenant, nil); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "probe budget of tenant %s cleared: its probes are refused\n", *tenant)
		return nil
	}
	if err := eng.SetProbeBudget(ctx, *tenant, micros); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "probe budget of tenant %s is %d micros a month\n", *tenant, *micros)
	return nil
}

// writePrivate writes production data so that only its owner can read it. The
// mode of WriteFile applies to a new file only, so a report written over an
// existing world-readable file would stay readable: Chmod settles it.
func writePrivate(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
