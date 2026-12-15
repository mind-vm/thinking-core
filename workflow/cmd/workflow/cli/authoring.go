package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/mind-vm/thinking-core/workflow"
)

const caseUsage = `usage: workflow case list --tenant ID [--status criteria|confirmed|closed]
       workflow case show --tenant ID --case ID
       workflow case confirm --tenant ID --case ID --hash HASH
       workflow case close --tenant ID --case ID
       workflow case propose-edits --tenant ID --case ID [--code-hash HASH] [--authoring-packs a,b]
       workflow case withdraw --tenant ID --case ID --scenario NAME...

The last two are for diagram edits: see workflow case propose-edits -h.

Authoring cases (ADR-0034). show prints the criteria and their hash; confirm
freezes exactly the criteria whose hash you name, so what you confirm is what
you read. These commands act as the tenant's administrator ("cli"). The
engine's own rule still holds, by name: whoever opened a case does not confirm
it. The administrator here is called "cli", so it can confirm a case the tenant
token opened over the API (named "tenant" or "tenant:<X-Actor>"), but not one
opened by "cli" itself. A person should confirm as a principal with the
publisher role over the API.
`

const proposalUsage = `usage: workflow proposal list --tenant ID [--case ID]
       workflow proposal show --tenant ID --proposal ID [--text] [--format mermaid]
       workflow proposal publish --tenant ID --proposal ID
       workflow proposal decline --tenant ID --proposal ID --reason TEXT

list without --case covers the tenant's newest 1000 cases only; name a case
for an older one. show prints the Vorlage a person reads before publishing: JSON by default,
--text for a page to read in a terminal, --format mermaid for the draft's
diagram. publish makes a ready proposal the definition's next version;
decline records why not.
`

func authoringActor() workflow.Actor { return workflow.Actor{Name: "cli", Admin: true} }

func printJSON(w io.Writer, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(b))
	return err
}

func runCase(ctx context.Context, args []string, stdout, stderr io.Writer, opts Options) error {
	if len(args) == 0 {
		return errors.New(strings.TrimRight(caseUsage, "\n"))
	}
	sub := args[0]
	fs := newFlags("case "+sub, stderr)
	fs.Usage = func() { fmt.Fprint(stderr, caseUsage) }
	tenant := fs.String("tenant", "", "tenant id")
	id := fs.String("case", "", "case id")
	hash := fs.String("hash", "", "the criteria_hash you read (confirm)")
	status := fs.String("status", "", "list: only cases in this status")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	usage := errors.New(strings.TrimRight(caseUsage, "\n"))
	if *tenant == "" || fs.NArg() != 0 {
		return usage
	}
	switch sub {
	case "list":
	case "show", "close":
		if *id == "" {
			return usage
		}
	case "confirm":
		if *id == "" || *hash == "" {
			return usage
		}
	default:
		return usage
	}
	eng, closeFn, err := adminEngineWith(ctx, opts)
	if err != nil {
		return err
	}
	defer closeFn()
	var out any
	switch sub {
	case "list":
		list, e := eng.Cases(ctx, *tenant, authoringActor(), *status)
		out, err = map[string]any{"cases": list}, e
	case "show":
		out, err = eng.Case(ctx, *tenant, authoringActor(), *id)
	case "confirm":
		out, err = eng.ConfirmCriteria(ctx, *tenant, authoringActor(), *id, *hash)
	case "close":
		out, err = eng.CloseCase(ctx, *tenant, authoringActor(), *id)
	}
	if err != nil {
		return err
	}
	return printJSON(stdout, out)
}

func runProposal(ctx context.Context, args []string, stdout, stderr io.Writer, opts Options) error {
	if len(args) == 0 {
		return errors.New(strings.TrimRight(proposalUsage, "\n"))
	}
	sub := args[0]
	fs := newFlags("proposal "+sub, stderr)
	fs.Usage = func() { fmt.Fprint(stderr, proposalUsage) }
	tenant := fs.String("tenant", "", "tenant id")
	caseID := fs.String("case", "", "list: only this case's proposals")
	id := fs.String("proposal", "", "proposal id")
	text := fs.Bool("text", false, "show: a page to read instead of JSON")
	format := fs.String("format", "", "show: mermaid prints the draft's diagram")
	reason := fs.String("reason", "", "decline: why; the author reads it")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	usage := errors.New(strings.TrimRight(proposalUsage, "\n"))
	if *tenant == "" || fs.NArg() != 0 || (*format != "" && *format != "mermaid") || (*text && *format != "") {
		return usage
	}
	switch sub {
	case "list":
	case "show", "publish":
		if *id == "" {
			return usage
		}
	case "decline":
		if *id == "" || *reason == "" {
			return usage
		}
	default:
		return usage
	}
	eng, closeFn, err := adminEngineWith(ctx, opts)
	if err != nil {
		return err
	}
	defer closeFn()
	act := authoringActor()
	var out any
	switch sub {
	case "list":
		var list []workflow.Proposal
		if *caseID != "" {
			list, err = eng.Proposals(ctx, *tenant, act, *caseID)
		} else {
			list, err = allProposals(ctx, eng, *tenant, act)
		}
		out = map[string]any{"proposals": list}
	case "show":
		var rv workflow.Review
		if rv, err = eng.Review(ctx, *tenant, act, *id); err != nil {
			return err
		}
		switch {
		case *format == "mermaid":
			_, err = fmt.Fprint(stdout, rv.Mermaid)
			return err
		case *text:
			_, err = io.WriteString(stdout, reviewText(rv))
			return err
		}
		out = rv
	case "publish":
		out, err = eng.PublishProposal(ctx, *tenant, act, *id)
	case "decline":
		out, err = eng.DeclineProposal(ctx, *tenant, act, *id, *reason)
	}
	if err != nil {
		return err
	}
	return printJSON(stdout, out)
}

// allProposals walks the cases Cases returns, which is its page (the newest
// ones): the usage says so, since a silently short list reads as complete.
func allProposals(ctx context.Context, eng *workflow.Engine, tenant string, act workflow.Actor) ([]workflow.Proposal, error) {
	cases, err := eng.Cases(ctx, tenant, act, "")
	if err != nil {
		return nil, err
	}
	out := []workflow.Proposal{}
	for _, c := range cases {
		ps, err := eng.Proposals(ctx, tenant, act, c.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, ps...)
	}
	return out, nil
}

// reviewText is the Vorlage for a terminal. It carries the same facts as the
// JSON, in the order a person weighs them: what was asked, what the engine
// found, what the change is, what it widens.
func reviewText(rv workflow.Review) string {
	var b strings.Builder
	p, c := rv.Proposal, rv.Case
	fmt.Fprintf(&b, "Proposal %s (revision %d) for %s: %s\n", p.ID, p.Revision, c.DefinitionID, strings.ToUpper(p.Status))
	fmt.Fprintf(&b, "proposed by %s, base version %d, %d live instance(s) of it\n", p.ProposedBy, p.BaseVersion, rv.LiveInstances)
	fmt.Fprintf(&b, "\nIntent\n  %s\n", c.Intent)
	fmt.Fprintf(&b, "\nCriteria\n")
	for _, k := range rv.Criteria {
		mark := "covered"
		if !k.Covered {
			mark = "NOT covered"
		}
		note := ""
		if !k.Confirmed {
			note = " (not confirmed by a person)"
		}
		fmt.Fprintf(&b, "  %s %s: %s%s [%s]\n", k.ID, mark, k.Text, note, strings.Join(k.Scenarios, ", "))
	}
	fmt.Fprintf(&b, "\nScenarios\n")
	for _, s := range rv.Stories {
		res := "passed"
		if !s.Passed {
			res = "FAILED"
		}
		fmt.Fprintf(&b, "  %s (%s, %s): %s\n", s.Name, s.By, res, s.Story)
	}
	if len(rv.Blockers) > 0 {
		fmt.Fprintf(&b, "\nBlockers\n")
		for _, x := range rv.Blockers {
			fmt.Fprintf(&b, "  - %s\n", x)
		}
	}
	if len(rv.Widened) > 0 {
		fmt.Fprintf(&b, "\nWidened\n")
		for _, x := range rv.Widened {
			fmt.Fprintf(&b, "  - %s\n", x)
		}
	}
	if len(rv.Fields) > 0 {
		fmt.Fprintf(&b, "\nFields\n")
		for _, f := range rv.Fields {
			fmt.Fprintf(&b, "  %s: %s -> %s\n", f.Field, f.Was, f.Now)
		}
	}
	if rv.MutantsRun {
		killed := 0
		for _, m := range rv.Mutants {
			if m.Outcome == workflow.MutantKilled {
				killed++
			}
		}
		fmt.Fprintf(&b, "\nCounter-tests: %d of %d wrong copies caught\n", killed, len(rv.Mutants))
	}
	if len(rv.Obligations) > 0 {
		fmt.Fprintf(&b, "Uncovered: %d\n", len(rv.Obligations))
	}
	fmt.Fprintf(&b, "\nDiff\n%s\n", rv.Diff)
	return b.String()
}

const caseEditsUsage = `usage: workflow case propose-edits --tenant ID --case ID [--code-hash HASH] [--authoring-packs a,b]
       workflow case withdraw --tenant ID --case ID --scenario NAME...

propose-edits proposes the draft a diagram edit made (workflow diagram edit
--tenant). Without --code-hash it proposes the newest edit of the case at that
moment and prints its hash (code_hash=...) first; name --code-hash to propose
exactly the edit you read. withdraw drops carried scenarios by name, before the
criteria are confirmed. As the administrator "cli".

exit: 0 done, 1 refused (the reason on stderr), 2 usage, 3 internal

flags:
`

// runCaseEdits is case propose-edits and case withdraw, with flag sets of
// their own: a flag of another subcommand is a usage error, and so is a
// missing one, with exit 2 as the offline edit has it.
func runCaseEdits(ctx context.Context, sub string, args []string, stdout, stderr io.Writer, opts Options) int {
	cmd := "case " + sub
	fs := newFlags(cmd, stderr)
	fs.Usage = func() { fmt.Fprint(stderr, caseEditsUsage); fs.PrintDefaults() }
	tenant := fs.String("tenant", "", "tenant id")
	id := fs.String("case", "", "case id")
	var codeHash, packs *string
	var scenarios stringList
	if sub == "propose-edits" {
		codeHash = fs.String("code-hash", "", "the code hash of the edit you read (default: the newest edit's)")
		packs = fs.String("authoring-packs", "", authoringPacksUsage)
	} else {
		fs.Var(&scenarios, "scenario", "a carried scenario's name; repeatable")
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return exitSimUsage
	}
	usageErr := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "workflow "+cmd+": "+format+"\n", a...)
		return exitSimUsage
	}
	switch {
	case fs.NArg() > 0:
		return usageErr("unexpected argument %q", fs.Arg(0))
	case *tenant == "" || *id == "":
		return usageErr("--tenant and --case are required")
	case sub == "withdraw" && len(scenarios) == 0:
		return usageErr("name the carried scenarios to withdraw with --scenario")
	}
	var eng *workflow.Engine
	var closeFn func()
	var err error
	if sub == "propose-edits" {
		eng, closeFn, err = adminEngineProposing(ctx, opts, *packs, flagSet(fs, "authoring-packs"))
	} else {
		eng, closeFn, err = adminEngineWith(ctx, opts)
	}
	if err != nil {
		fmt.Fprintf(stderr, "workflow %s: %v\n", cmd, err)
		return exitInternal
	}
	defer closeFn()
	var out any
	if sub == "withdraw" {
		out, err = eng.WithdrawScenarios(ctx, *tenant, authoringActor(), *id, scenarios)
	} else {
		h := *codeHash
		if h == "" {
			last, e := eng.LatestDiagramEdit(ctx, *tenant, authoringActor(), *id)
			if e != nil {
				return reportRefusal(stderr, cmd, e)
			}
			h = last.CodeHash
		}
		fmt.Fprintf(stdout, "code_hash=%s\n", h)
		out, err = eng.ProposeDiagramDraft(ctx, *tenant, authoringActor(), *id, h, "")
	}
	if err != nil {
		return reportRefusal(stderr, cmd, err)
	}
	if err := printJSON(stdout, out); err != nil {
		fmt.Fprintf(stderr, "workflow %s: %v\n", cmd, err)
		return exitInternal
	}
	return 0
}
