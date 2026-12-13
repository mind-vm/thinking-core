package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/mind-vm/thinking-core/workflow"
)

// runTriggers shows what a workflow's schedules will do, so that an author
// can read the times a schedule means before it fires them.
func runTriggers(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	const usage = "usage: workflow triggers list --tenant ID --definition X\n       workflow triggers next (--tenant ID --definition X | --file FILE) [-n 5]"
	if len(args) == 0 || (args[0] != "list" && args[0] != "next") {
		return errors.New(usage)
	}
	sub := args[0]
	fs := newFlags("triggers "+sub, stderr)
	tenant, def, version := versionFlags(fs)
	file := fs.String("file", "", "definition JSON file (next, offline)")
	n := fs.Int("n", 5, "how many fires to list per trigger")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if sub == "next" && *file != "" {
		d, err := readDefinitionFile(*file)
		if err != nil {
			return err
		}
		return printNext(stdout, d.Triggers.Cron, *n)
	}
	if *tenant == "" || *def == "" {
		return errors.New(usage)
	}
	eng, closeFn, err := adminEngine(ctx)
	if err != nil {
		return err
	}
	defer closeFn()
	if sub == "next" {
		d, err := eng.GetDefinition(ctx, *tenant, *def, *version)
		if err != nil {
			return err
		}
		return printNext(stdout, d.Triggers.Cron, *n)
	}
	ts, err := eng.Triggers(ctx, *tenant, *def)
	if err != nil {
		return err
	}
	if len(ts) == 0 {
		fmt.Fprintf(stdout, "%s has no cron triggers\n", *def)
	}
	for _, t := range ts {
		fmt.Fprintf(stdout, "%s  %q %s  next %s  version %d  overlap %s  missed %s\n", t.Name, t.Schedule, t.TZ,
			t.NextFireAt.UTC().Format(time.RFC3339), t.SourceVersion, t.Overlap, t.Missed)
		for _, r := range t.Runs {
			fmt.Fprintf(stdout, "    %s  %-15s %s\n", r.Slot.UTC().Format(time.RFC3339), r.Status, r.Reason)
		}
	}
	return nil
}

func printNext(w io.Writer, cron []workflow.CronTrigger, n int) error {
	if len(cron) == 0 {
		fmt.Fprintln(w, "no cron triggers")
		return nil
	}
	for _, c := range cron {
		fires, err := workflow.NextFires(c, time.Now(), n)
		if err != nil {
			return fmt.Errorf("%s: %w", c.Name, err)
		}
		tz := c.TZ
		if tz == "" {
			tz = "UTC"
		}
		fmt.Fprintf(w, "%s  %q %s\n", c.Name, c.Schedule, tz)
		for _, f := range fires {
			fmt.Fprintf(w, "    %s\n", f.Format(time.RFC3339))
		}
	}
	return nil
}
