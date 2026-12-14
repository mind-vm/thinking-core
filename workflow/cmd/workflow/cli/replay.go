package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

const replayUsage = `usage: workflow replay --tenant ID (--scenario FILE | --workflow ID[@VERSION]) [--definition FILE]
                       [--instance ID]... | [--since 24h|TIME [--until TIME] [--limit N]]
                       [--wait 60s] [--out FILE]

Runs a workflow again over ended instances and says where it leaves what they
did. Each instance's record answers the new code: its input, signals,
approvals, children and the results of its function calls. Nothing is asked of
a model or of a real system, and nothing is written to the instances,
approvals or outbox. Use --definition to replay a draft, the next version
before it is published.

The workflow is named by a scenario file with a replay block (replay: {}), or
with --workflow. The instances are named with --instance (up to 50) or taken
from a window: the newest ended top-level instances created between --since
and --until (RFC 3339, or a duration such as 24h meaning that long ago;
--until defaults to now). A replay needs one or the other.

The report is JSON on stdout, or in --out; one line per run goes to stderr. It
holds production data: it is kept for the retention period and may be read only
with the tenant token or the replay or shadow role. --wait is how long to wait
for the runs (default 60s); the replay goes on after, and is read with
GET /v1/replays/ID.

flags:
`

// runReplay starts a replay straight through the engine, like shadow: the
// person at the terminal holds the database URL, which is more than the
// tenant token or role the API route would ask for. A worker process must be
// running; the command only queues and waits.
func runReplay(ctx context.Context, args []string, stdout, stderr io.Writer, opts Options) error {
	fs := newFlags("replay", stderr)
	fs.Usage = func() { fmt.Fprint(stderr, replayUsage); fs.PrintDefaults() }
	tenant := fs.String("tenant", "", "tenant id")
	scen := fs.String("scenario", "", "scenario file (YAML or JSON) with a replay block")
	wf := fs.String("workflow", "", "the workflow to replay, ID or ID@VERSION, instead of a scenario file")
	defFile := fs.String("definition", "", "definition JSON to replay as a draft instead of the published one")
	since := fs.String("since", "", "window start: RFC 3339 time, or a duration such as 24h ago")
	until := fs.String("until", "", "window end: RFC 3339 time or a duration ago (default now)")
	limit := fs.Int("limit", 0, "window: at most this many instances (default 20, cap 50)")
	waitFor := fs.Duration("wait", time.Minute, "how long to wait for the runs")
	out := fs.String("out", "", "write the JSON report here instead of stdout")
	var instances stringList
	fs.Var(&instances, "instance", "an ended instance to replay (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	usage := errors.New(replayUsage[:len(replayUsage)-len("\nflags:\n")])
	if *tenant == "" || (*scen == "") == (*wf == "") || fs.NArg() != 0 {
		return usage
	}
	if *limit != 0 && *since == "" {
		return errors.New("--limit needs --since: it bounds a window")
	}
	if len(instances) > 0 && (*since != "" || *until != "" || *limit != 0) {
		return errors.New("name instances or a window, not both")
	}

	var sc *scenario.Scenario
	if *wf != "" {
		// The scenario of a replay has no fields of its own, so a person who
		// names the workflow has nothing left to write in a file.
		sc = &scenario.Scenario{Name: "replay-" + *wf, Workflow: *wf, Replay: &scenario.Replay{}}
	} else {
		raw, err := os.ReadFile(*scen)
		if err != nil {
			return err
		}
		var perr error
		if sc, perr = scenario.Parse(raw); perr != nil {
			return fmt.Errorf("%s: %w", *scen, perr)
		}
	}
	req := workflow.ReplayRequest{Scenario: sc, Instances: instances}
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
		var err error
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
	rec, err := eng.StartReplay(ctx, *tenant, actor, req)
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "replay %s queued: %d run(s); it expires %s\n", rec.ID, rec.Runs, rec.ExpiresAt.Format(time.RFC3339))

	deadline := time.Now().Add(*waitFor)
	for rec.Status != workflow.SimDone && rec.Status != workflow.SimFailed {
		if !time.Now().Add(250 * time.Millisecond).Before(deadline) {
			return fmt.Errorf("replay %s is %s (%d of %d runs finished) after %s; it goes on, read it with GET /v1/replays/%s",
				rec.ID, rec.Status, rec.FinishedRuns, rec.Runs, *waitFor, rec.ID)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		if rec, err = eng.ReplayRun(ctx, *tenant, actor, rec.ID); err != nil {
			return err
		}
	}
	if rec.Status == workflow.SimFailed || rec.Result == nil {
		return fmt.Errorf("replay %s failed: %s", rec.ID, rec.Failure)
	}

	diverged := 0
	for _, r := range rec.Result.Runs {
		for _, l := range replayRunLines(rec.Result.Scenario, r) {
			fmt.Fprintln(stderr, l)
		}
		if r.Replay != nil && r.Replay.Divergence != nil || !r.Passed() {
			diverged++
		}
	}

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
	if diverged > 0 {
		return fmt.Errorf("%d of %d runs left the record or failed", diverged, len(rec.Result.Runs))
	}
	return nil
}

// replayRunLines is the one place a replay run is written as text: the verdict
// line, what it replayed, how far it followed the record, and the shadow diff
// line against what the instance did.
func replayRunLines(name string, r scenario.Result) []string {
	lines := []string{runLine(name, r)}
	if r.Source != nil {
		lines = append(lines, fmt.Sprintf("  replayed instance %s (v%d, created %s)",
			r.Source.InstanceID, r.Source.Version, r.Source.CreatedAt.Format(time.RFC3339)))
	}
	if r.Replay != nil {
		lines = append(lines, "  "+replayLine(r.Replay))
	}
	if r.Diff != nil {
		lines = append(lines, "  "+diffLine(r.Diff))
	}
	return lines
}

func replayLine(i *scenario.ReplayInfo) string {
	d := i.Divergence
	if d == nil {
		return fmt.Sprintf("replay: matches the record (%d calls)", i.Recorded)
	}
	s := fmt.Sprintf("replay: leaves the record at call %d (was %s, now %s)", d.Index, d.Was, d.Now)
	if d.Line > 0 {
		s += fmt.Sprintf(" at %d:%d", d.Line, d.Col)
	}
	return s
}
