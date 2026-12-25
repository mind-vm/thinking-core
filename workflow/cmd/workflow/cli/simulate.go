package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// Exit codes of `workflow simulate`. They are separate from the rest of the
// command's 0/1 because a CI job has to tell "the agent misbehaved" (fix the
// definition) from "the scenario file is wrong" (fix the file) from "the
// simulator itself broke" (page someone).
const (
	exitSimFailed = 1
	exitSimUsage  = 2
	exitSimInfra  = 3
)

const simulateUsage = `usage: workflow simulate --scenario FILE|DIR [flags]

Runs scenarios against a definition with nothing real behind them: no
database, no model, no network. The report is JSON on stdout (an array for a
directory); one line per run goes to stderr.

A scenario with model: real and a probe: block is a model probe: it asks the
real model N times and the file says how many must pass. It runs only with
--probe, which needs OPENAI_API_KEY (and OPENAI_BASE_URL) in the environment
and --max-cost-micros; without it the probe is listed on stderr and not run.

exit codes: 0 every run passed (a probe: its threshold was met), 1 an
expectation failed (a probe: its threshold was missed), 2 usage or a file
that does not parse, 3 the simulator could not carry a run out (a probe: a run
ended in error, such as the cost cap, and the threshold was not met).

flags:
`

// runSimulate returns the exit code itself: Run's error path knows only 1.
func runSimulate(ctx context.Context, args []string, stdout, stderr io.Writer, opts Options) int {
	fs := newFlags("simulate", stderr)
	fs.Usage = func() { fmt.Fprint(stderr, simulateUsage); fs.PrintDefaults() }
	scen := fs.String("scenario", "", "scenario file (YAML or JSON), or a directory of them")
	defFile := fs.String("definition", "", "definition JSON, as for `definition put`; used when the scenario names it")
	defDir := fs.String("definitions", "", "a directory of definition JSON files; the scenario's agent: or workflow: is found there by id (a version after @ is ignored: a file has one)")
	polFile := fs.String("policy", "", "tenant policy JSON (tenants.policy); default {}")
	runs := fs.Int("runs", 1, "times each scenario runs")
	out := fs.String("out", "", "write the JSON report here instead of stdout")
	probe := fs.Bool("probe", false, "run the model probes (scenarios with probe:) on the real model; spends money")
	maxCost := fs.Int64("max-cost-micros", 0, "with --probe: the most the whole command may spend, in millionths of the pricing's currency (required)")
	parallel := fs.Int("parallel", 4, "with --probe: runs of one probe that ask the model at once (1 to 8)")
	coverage := fs.String("coverage", "", "write what the runs covered of the workflow's diagram here, as Flowit status JSON (every scenario must run one workflow)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return exitSimUsage
	}
	usageErr := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "workflow simulate: "+format+"\n", a...)
		return exitSimUsage
	}
	if fs.NArg() > 0 {
		return usageErr("unexpected argument %q", fs.Arg(0))
	}
	if *scen == "" {
		return usageErr("--scenario is required")
	}
	if *runs < 1 {
		return usageErr("--runs must be at least 1")
	}
	runsGiven := false
	fs.Visit(func(f *flag.Flag) { runsGiven = runsGiven || f.Name == "runs" })
	if *probe && *maxCost <= 0 {
		return usageErr("--probe spends money: give --max-cost-micros, the most the command may spend")
	}
	if *parallel < 1 || *parallel > 8 {
		return usageErr("--parallel must be between 1 and 8")
	}

	files, isDir, err := scenarioFiles(*scen)
	if err != nil {
		return usageErr("%v", err)
	}
	var fileDef *workflow.Definition
	if *defFile != "" {
		d, err := readSimDefinition(*defFile)
		if err != nil {
			return usageErr("%v", err)
		}
		fileDef = &d
	}
	var dirDefs *definitionDir
	if *defDir != "" {
		var err error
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

	// Every file is read and checked before any runs: a typo in the last
	// scenario of a directory should not cost the first ninety seconds.
	type job struct {
		file string
		sc   *scenario.Scenario
		def  workflow.Definition
		// agents are the definitions a workflow's agent() may start, by the
		// name the workflow calls them.
		agents map[string]workflow.Definition
	}
	jobs := make([]job, 0, len(files))
	var skipped []string
	probes := 0
	var covDef *workflow.Definition
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			return usageErr("%v", err)
		}
		sc, err := scenario.Parse(raw)
		if err != nil {
			return usageErr("%s: %v", f, err)
		}
		if err := sc.Validate(); err != nil {
			return usageErr("%s: %v", f, err)
		}
		if sc.Replay != nil {
			return usageErr("%s: %v", f, workflow.ErrReplayScenario)
		}
		if sc.Shadow != nil {
			// Caught here so it is a usage error, not a run that fails later.
			return usageErr("%s: %v", f, workflow.ErrShadowScenario)
		}
		if sc.IsProbe() {
			if !*probe {
				// Listed, not run, and not counted by the exit code: an offline
				// run stays scripted and free, and a CI job that forgot --probe
				// sees the count below.
				skipped = append(skipped, f)
				continue
			}
			probes++
		}
		def, err := resolveDefinition(sc, fileDef, dirDefs)
		if err != nil {
			return usageErr("%s: %v", f, err)
		}
		jobs = append(jobs, job{f, sc, def, agentDefinitions(def, dirDefs)})
		if *coverage != "" {
			// One picture needs one diagram: runs of two workflows, or of two
			// versions of one, would be counted onto nodes that are not the
			// same nodes.
			switch {
			case def.Kind != workflow.KindWorkflow:
				return usageErr("--coverage: %s simulates an agent, which has no diagram", f)
			case covDef == nil:
				d := def
				covDef = &d
			case workflow.CodeHash(covDef.Code) != workflow.CodeHash(def.Code):
				return usageErr("--coverage: %s runs another workflow than %s; coverage is of one diagram", f, files[0])
			}
		}
	}

	if len(skipped) > 0 {
		fmt.Fprintf(stderr, "workflow simulate: %d model probe(s) not run: model probe (pass --probe): %s\n", len(skipped), strings.Join(skipped, ", "))
	}
	var probeClient llm.Client
	if probes > 0 {
		var err error
		if probeClient, err = llm.NewOpenAI(llm.ConfigFromEnv()); err != nil {
			return usageErr("--probe: %v", err)
		}
	}

	opt := workflow.Options{Capabilities: opts.Capabilities, Effects: opts.Effects, Languages: opts.Languages}
	mkInput := func(j job, runsSet bool) workflow.SimulationInput {
		in := workflow.SimulationInput{Scenario: j.sc, Definition: j.def, Agents: j.agents, Policy: policy}
		if runsSet || !j.sc.IsProbe() {
			// A probe's runs are the file's; a --runs that differs is refused by
			// Simulate, and one that is absent is the file's own.
			in.Runs = *runs
		}
		return in
	}
	// Every refusal that needs no model comes before the first probe spends:
	// a mistake in the last file must not cost the first ones' money.
	for _, j := range jobs {
		if !j.sc.IsProbe() {
			continue
		}
		in := mkInput(j, runsGiven)
		in.Probe = &workflow.Probe{Client: probeClient, MaxCostMicros: *maxCost, Parallel: *parallel}
		if err := workflow.CheckProbe(opt, in); err != nil {
			return usageErr("%s: %v", j.file, err)
		}
	}
	reports := make([]*scenario.Report, 0, len(jobs))
	code := 0
	left := *maxCost
	failed := false
	for _, j := range jobs {
		in := mkInput(j, runsGiven)
		if j.sc.IsProbe() {
			if left <= 0 {
				fmt.Fprintf(stderr, "%s: not run: the --max-cost-micros of %d is spent\n", j.sc.Name, *maxCost)
				code = exitSimInfra
				continue
			}
			in.Probe = &workflow.Probe{Client: probeClient, MaxCostMicros: left, Parallel: *parallel}
		}
		rep, err := workflow.Simulate(ctx, opt, in)
		if err != nil {
			fmt.Fprintf(stderr, "workflow simulate: %s: %v\n", j.file, err)
			// What was gathered is still written below: a probe that already
			// ran has been paid for.
			if errors.Is(err, workflow.ErrUnknownPack) || errors.Is(err, workflow.ErrInvalidDefinition) || errors.Is(err, workflow.ErrProbeInput) {
				code = exitSimUsage
			} else {
				code = exitSimInfra
			}
			failed = true
			break
		}
		reports = append(reports, rep)
		if p := rep.Summary.Probe; p != nil {
			left -= p.CostMicros
			code = max(code, reportProbe(stderr, rep, p))
			continue
		}
		for _, r := range rep.Runs {
			fmt.Fprintln(stderr, runLine(rep.Scenario, r))
			switch {
			case r.Status == scenario.StatusError:
				code = exitSimInfra
			case !r.Passed() && code == 0:
				code = exitSimFailed
			}
		}
	}

	if *coverage != "" && len(jobs) > 0 && !failed {
		st, err := workflow.CoverageOf(opt, *covDef, jobs[0].agents, reports)
		if err != nil {
			fmt.Fprintf(stderr, "workflow simulate: --coverage: %v\n", err)
			return exitSimUsage
		}
		cb, err := json.MarshalIndent(st, "", "  ")
		if err == nil {
			err = os.WriteFile(*coverage, append(cb, '\n'), 0o644)
		}
		if err != nil {
			fmt.Fprintf(stderr, "workflow simulate: %v\n", err)
			return exitSimInfra
		}
	}

	if failed && len(reports) == 0 {
		return code
	}
	var v any = reports
	if len(reports) == 1 && !isDir {
		v = reports[0]
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		fmt.Fprintf(stderr, "workflow simulate: %v\n", err)
		return exitSimInfra
	}
	b = append(b, '\n')
	if *out != "" {
		if err := os.WriteFile(*out, b, 0o644); err != nil {
			fmt.Fprintf(stderr, "workflow simulate: %v\n", err)
			return exitSimInfra
		}
	} else if _, err := stdout.Write(b); err != nil {
		return exitSimInfra
	}
	return code
}

// scenarioFiles is the one file, or a directory's scenarios in name order so
// the output of two invocations lines up.
func scenarioFiles(path string) (files []string, isDir bool, err error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, false, err
	}
	if !st.IsDir() {
		return []string{path}, false, nil
	}
	ents, err := os.ReadDir(path)
	if err != nil {
		return nil, true, err
	}
	for _, e := range ents {
		switch strings.ToLower(filepath.Ext(e.Name())) {
		case ".yaml", ".yml", ".json":
			if !e.IsDir() {
				files = append(files, filepath.Join(path, e.Name()))
			}
		}
	}
	sort.Strings(files)
	if len(files) == 0 {
		return nil, true, fmt.Errorf("%s holds no .yaml, .yml or .json scenario", path)
	}
	return files, true, nil
}

// readSimDefinition reads a definition file as `definition put` does, so the
// definition simulated is the one that would be published, workflow code and
// all.
func readSimDefinition(path string) (workflow.Definition, error) {
	return readDefinitionFile(path)
}

// parseInlineDefinition reads a scenario's own definition. Unlike a file it
// may leave out the id (the report calls it a draft).
func parseInlineDefinition(raw []byte) (workflow.Definition, error) {
	var peek struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &peek)
	if peek.ID == "" {
		raw = withDraftID(raw)
	}
	return parseDefinitionFile(raw, "definition", "")
}

func withDraftID(raw []byte) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return raw // the strict parse reports what is wrong
	}
	m["id"] = json.RawMessage(`"draft"`)
	b, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return b
}

// definitionDir is a directory's definition files by id. A file that does not
// parse is remembered, not fatal: the directory may hold other JSON, and only
// the one a scenario needs has to be good.
type definitionDir struct {
	dir  string
	defs map[string]workflow.Definition
	bad  []string
}

func readDefinitionDir(dir string) (*definitionDir, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	d := &definitionDir{dir: dir, defs: map[string]workflow.Definition{}}
	from := map[string]string{}
	for _, e := range ents {
		if e.IsDir() || strings.ToLower(filepath.Ext(e.Name())) != ".json" {
			continue
		}
		path := filepath.Join(dir, e.Name())
		def, err := readDefinitionFile(path)
		if err != nil {
			d.bad = append(d.bad, err.Error())
			continue
		}
		if prev, dup := from[def.ID]; dup {
			return nil, fmt.Errorf("%s: definition %q is in %s and %s", dir, def.ID, prev, path)
		}
		from[def.ID], d.defs[def.ID] = path, def
	}
	return d, nil
}

// agentDefinitions are the definitions --definitions holds for the agents a
// workflow declares. One it does not hold is left out, not an error: a
// scenario that only stubs that agent does not need it, and one that runs it
// is refused by the simulator with the name.
func agentDefinitions(def workflow.Definition, dirDefs *definitionDir) map[string]workflow.Definition {
	if def.Kind != workflow.KindWorkflow || dirDefs == nil {
		return nil
	}
	out := map[string]workflow.Definition{}
	for name := range def.Agents {
		if a, ok := dirDefs.defs[name]; ok && a.Kind != workflow.KindWorkflow {
			out[name] = a
		}
	}
	return out
}

// resolveDefinition prefers what the scenario carries: an inline draft is the
// thing under test, and a flag silently overriding it would test something
// else. Then --definition, then --definitions by id.
func resolveDefinition(sc *scenario.Scenario, fileDef *workflow.Definition, dirDefs *definitionDir) (workflow.Definition, error) {
	if len(sc.Definition) > 0 {
		d, err := parseInlineDefinition(sc.Definition)
		if err != nil {
			return d, fmt.Errorf("definition: %w", err)
		}
		return d, nil
	}
	field, ref := "agent", sc.Agent
	if sc.Workflow != "" {
		field, ref = "workflow", sc.Workflow
	}
	id, _, _ := strings.Cut(ref, "@")
	if fileDef != nil && fileDef.ID == id {
		return *fileDef, nil
	}
	if dirDefs != nil {
		if d, ok := dirDefs.defs[id]; ok {
			return d, nil
		}
		msg := fmt.Sprintf("scenario names %s %q, which --definitions %s does not hold", field, ref, dirDefs.dir)
		if len(dirDefs.bad) > 0 {
			msg += "; files that did not read: " + strings.Join(dirDefs.bad, "; ")
		}
		return workflow.Definition{}, errors.New(msg)
	}
	if fileDef != nil {
		return workflow.Definition{}, fmt.Errorf("scenario names %s %q but --definition is %q", field, ref, fileDef.ID)
	}
	return workflow.Definition{}, fmt.Errorf("scenario names %s %q but gives no definition: add a `definition:` to the scenario or pass --definition FILE or --definitions DIR", field, ref)
}

func runLine(name string, r scenario.Result) string {
	verdict := "pass"
	if !r.Passed() {
		verdict = "FAIL"
	}
	line := fmt.Sprintf("%s run %d: %s %s, %d calls, %d gaps", name, r.Run, verdict, r.Status, len(r.Calls), len(r.Gaps))
	if r.Failure != "" {
		line += ": " + r.Failure
	}
	if r.Expect != nil {
		for _, c := range r.Expect.Checks {
			if !c.Passed {
				line += fmt.Sprintf("\n  failed %s: %s", c.Check, c.Detail)
			}
		}
	}
	return line
}

// reportProbe prints a probe's quote and the runs that did not pass, and
// returns the exit code its verdict asks for. A run that missed is not a
// failure of the command: the file said how many may.
func reportProbe(stderr io.Writer, rep *scenario.Report, p *scenario.ProbeSummary) int {
	for _, r := range rep.Runs {
		if !r.Passed() {
			fmt.Fprintln(stderr, runLine(rep.Scenario, r))
		}
	}
	fmt.Fprintf(stderr, "%s: %d of %d passed (needs %d): %s, %.4f USD, model %s\n",
		rep.Scenario, p.Passed, p.Runs, p.Required, p.Verdict, float64(p.CostMicros)/1e6, p.Model)
	for _, c := range p.Checks {
		if c.Failed > 0 {
			fmt.Fprintf(stderr, "  %s failed in %d of %d runs\n", c.Check, c.Failed, p.Runs)
		}
	}
	switch p.Verdict {
	case scenario.ProbeMissed:
		return exitSimFailed
	case scenario.ProbeIncomplete:
		fmt.Fprintf(stderr, "  %d run(s) ended in error, so this says nothing about the model\n", p.Errors)
		return exitSimInfra
	}
	return 0
}
