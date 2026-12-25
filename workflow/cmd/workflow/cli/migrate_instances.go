package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/mind-vm/thinking-core/workflow"
)

const migrateInstancesUsage = `usage: workflow migrate-instances --tenant ID --workflow X --from N --to M (--dry-run | --apply)
                                  [--instance ID]...

Moves the waiting instances of version N of a workflow onto version M, for the
ones a dry run proves safe: the new code must make the very calls the instance
already made and stop at the very wait it is stopped at. The others are left
alone and say why. Without --instance, every live instance of version N is
considered. --dry-run only prints the plan; --apply moves them. One of the two
is required, as the API requires dry_run: a rewrite is never the default.
Exit status is 1 when any instance failed.

Applying rewrites the script an instance will run when it wakes (ADR-0031).

flags:
`

type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

// runMigrateInstances goes straight through the engine like the other
// administrative commands: whoever holds the database URL holds more than the
// tenant token the API route asks for.
func runMigrateInstances(ctx context.Context, args []string, stdout, stderr io.Writer, opts Options) error {
	fs := newFlags("migrate-instances", stderr)
	fs.Usage = func() { fmt.Fprint(stderr, migrateInstancesUsage); fs.PrintDefaults() }
	tenant := fs.String("tenant", "", "tenant id")
	wf := fs.String("workflow", "", "workflow definition id")
	from := fs.Int("from", 0, "the version the instances run now")
	to := fs.Int("to", 0, "the version to move them to")
	dry := fs.Bool("dry-run", false, "print the plan, change nothing")
	apply := fs.Bool("apply", false, "move the instances the proof allows")
	var instances stringList
	fs.Var(&instances, "instance", "an instance to consider (repeatable); default every live instance of --from")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *tenant == "" || *wf == "" || *from <= 0 || *to <= 0 || fs.NArg() != 0 || *dry == *apply {
		return errors.New(migrateInstancesUsage[:len(migrateInstancesUsage)-len("\nflags:\n")])
	}
	eng, closeFn, err := adminEngineWith(ctx, Options{Languages: opts.Languages})
	if err != nil {
		return err
	}
	defer closeFn()
	res, err := eng.MigrateInstances(ctx, *tenant, workflow.MigrationSpec{
		Definition: *wf, From: *from, To: *to, Instances: instances, DryRun: *dry, By: workflow.Actor{Name: "cli", Admin: true},
	})
	if err != nil {
		return err
	}
	counts := map[string]int{}
	for _, r := range res {
		counts[r.Outcome]++
		fmt.Fprintf(stdout, "%s  %s  %s\n", r.InstanceID, r.Outcome, r.Reason)
		if r.At != nil {
			fmt.Fprintf(stdout, "    at call #%d: was %s, now %s", r.At.Index, r.At.Was, r.At.Now)
			if r.At.Line > 0 {
				fmt.Fprintf(stdout, " (line %d, col %d of version %d)", r.At.Line, r.At.Col, *to)
			}
			fmt.Fprintln(stdout)
		}
	}
	mode := ""
	if *dry {
		mode = " (dry run, nothing was changed)"
	}
	fmt.Fprintf(stdout, "%d instances: %d migrated, %d migratable, %d divergent, %d skipped, %d failed%s\n",
		len(res), counts[workflow.MigrationMigrated], counts[workflow.MigrationMigratable], counts[workflow.MigrationDivergent], counts[workflow.MigrationSkipped], counts[workflow.MigrationFailed], mode)
	if n := counts[workflow.MigrationFailed]; n > 0 {
		return fmt.Errorf("%d instances failed; nothing of them was changed", n)
	}
	return nil
}
