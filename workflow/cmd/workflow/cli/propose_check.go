package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

const proposeCheckUsage = `usage: workflow propose-check --file DEF.json --scenarios DIR --criteria FILE [flags]

Judges a draft workflow as the engine judges a proposal: every scenario passes,
every criterion has a passing scenario, every stage and every way out of a
branch is exercised, and every deliberately wrong copy of the code is caught by
a scenario. Nothing real is touched: no database, no model, no network. The
result is JSON on stdout and each blocker is a line on stderr.

The criteria file is a JSON list: [{"id": "K1", "text": "..."}]; a scenario
names the ones it stands for with criteria: [K1].

exit codes: 0 ready, 1 blocked, 2 usage or a file that does not parse, 3 the
check itself broke.

flags:
`

// runProposeCheck is for CI (Fachkonzept §19): the same CheckProposal the
// engine runs on a stored proposal, over files. It returns its own exit code
// because "blocked" is an answer, not a failure of the command.
func runProposeCheck(ctx context.Context, args []string, stdout, stderr io.Writer, opts Options) int {
	fs := newFlags("propose-check", stderr)
	fs.Usage = func() { fmt.Fprint(stderr, proposeCheckUsage); fs.PrintDefaults() }
	file := fs.String("file", "", "the draft workflow definition JSON, as for `definition put`")
	scen := fs.String("scenarios", "", "a directory of scenarios (or one file) that run the draft")
	crit := fs.String("criteria", "", "the criteria, a JSON list of {id, text}")
	defDir := fs.String("definitions", "", "a directory of definition JSON files; the draft's agents are found there by name")
	polFile := fs.String("policy", "", "tenant policy JSON (tenants.policy); default {}")
	maxMutants := fs.Int("max-mutants", 0, "counter-tests to run at most; 0 is the engine's default")
	deadline := fs.Duration("deadline", 0, "time the check may take; 0 is the engine's default")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return exitSimUsage
	}
	usageErr := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "workflow propose-check: "+format+"\n", a...)
		return exitSimUsage
	}
	switch {
	case fs.NArg() > 0:
		return usageErr("unexpected argument %q", fs.Arg(0))
	case *file == "" || *scen == "" || *crit == "":
		return usageErr("--file, --scenarios and --criteria are required")
	}

	def, err := readDefinitionFile(*file)
	if err != nil {
		return usageErr("%v", err)
	}
	if def.Kind != workflow.KindWorkflow {
		return usageErr("%s is an agent; a proposal is a workflow", *file)
	}
	var dirDefs *definitionDir
	if *defDir != "" {
		if dirDefs, err = readDefinitionDir(*defDir); err != nil {
			return usageErr("%v", err)
		}
	}
	var policy json.RawMessage
	if *polFile != "" {
		if policy, err = os.ReadFile(*polFile); err != nil {
			return usageErr("%v", err)
		}
		if !json.Valid(policy) {
			return usageErr("%s: not valid JSON", *polFile)
		}
	}
	raw, err := os.ReadFile(*crit)
	if err != nil {
		return usageErr("%v", err)
	}
	var criteria []workflow.Criterion
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&criteria); err != nil {
		return usageErr("%s: %v", *crit, err)
	}
	for _, c := range criteria {
		if c.ID == "" {
			return usageErr("%s: every criterion needs an id", *crit)
		}
	}

	files, _, err := scenarioFiles(*scen)
	if err != nil {
		return usageErr("%v", err)
	}
	var scenarios []*scenario.Scenario
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return usageErr("%v", err)
		}
		sc, err := scenario.Parse(b)
		if err != nil {
			return usageErr("%s: %v", f, err)
		}
		if err := sc.Validate(); err != nil {
			return usageErr("%s: %v", f, err)
		}
		if sc.Shadow != nil {
			return usageErr("%s: %v", f, workflow.ErrShadowScenario)
		}
		// The draft is the one thing under test: a scenario that carries its
		// own definition, or names another workflow, would pass against that
		// and say nothing about the draft.
		if id, _, _ := strings.Cut(sc.Workflow, "@"); len(sc.Definition) > 0 || id != def.ID {
			return usageErr("%s: a scenario of a proposal runs the draft (workflow: %s), not another definition", f, def.ID)
		}
		scenarios = append(scenarios, sc)
	}

	o := workflow.Options{Capabilities: opts.Capabilities, Effects: opts.Effects, Languages: opts.Languages}
	res, err := workflow.CheckProposal(ctx, o, workflow.CheckInput{
		Definition: def, Agents: agentDefinitions(def, dirDefs), Policy: policy,
		Scenarios: scenarios, Criteria: criteria, MaxMutants: *maxMutants, Deadline: *deadline,
	})
	if err != nil {
		fmt.Fprintf(stderr, "workflow propose-check: %v\n", err)
		if errors.Is(err, workflow.ErrUnknownPack) || errors.Is(err, workflow.ErrInvalidDefinition) {
			return exitSimUsage
		}
		return exitSimInfra
	}
	for _, b := range res.Blockers {
		fmt.Fprintln(stderr, "blocker: "+b)
	}
	out, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		fmt.Fprintf(stderr, "workflow propose-check: %v\n", err)
		return exitSimInfra
	}
	if _, err := stdout.Write(append(out, '\n')); err != nil {
		return exitSimInfra
	}
	if res.Status != workflow.CheckReady {
		return exitSimFailed
	}
	return 0
}
