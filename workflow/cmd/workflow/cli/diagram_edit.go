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
	"sort"
	"strings"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/diagram"
)

const diagramEditUsage = `usage: workflow diagram edit --file DEF.json --edits EDITS.json [--definitions DIR] [--roles a,b] [--out NEW.json]
       workflow diagram edit --tenant ID (--definition X --version N | --case C) --code-hash H --edits EDITS.json
                             [--idempotency-key K] [--authoring-packs a,b]

Applies typed edits (a JSON array of {op, node, ...}, node ids as printed by
workflow diagram) to a workflow's code, offline and without a database. The
diff of the code goes to stdout; the steps, warnings and renamed node ids go
to stderr (with --tenant everything but refusals goes to stdout). --out writes the definition with the edited code inline.

An approval may name only a role the definition already approves with, or one
given by --roles: offline there is no tenant to ask.

With --tenant the edit is made against the database as the tenant's
administrator ("cli"), and opens a case of its own (or, with --case, continues
one; --code-hash is then the hash of the draft the case holds, printed by the
last edit). --version and --code-hash are those of the diagram you read: an
edit to a version that has moved on, or to code you did not see, is refused.
It prints the case, the edit, the steps, warnings and renamed ids, what comes
next, and the proposal if the edit was proposed at once. A retry without
--idempotency-key opens a second case; with the same key and the same edits it
gets the first answer back. --authoring-packs (default $WORKFLOW_AUTHORING_PACKS,
then the build's list) names the packs a proposal may use, for the case that
this edit proposes at once. Publishing is not
for the one who edited: the administrator "cli" cannot publish what it edited.

exit: 0 applied, 1 refused (the code and reason on stderr), 2 usage, 3 internal

flags:
`

// exitEditRefused is a refusal of the edit itself, as against exitSimUsage for
// a command line that could not be run at all.
const exitEditRefused = 1

func runDiagramEdit(ctx context.Context, args []string, stdout, stderr io.Writer, opts Options) int {
	fs := newFlags("diagram edit", stderr)
	fs.Usage = func() { fmt.Fprint(stderr, diagramEditUsage); fs.PrintDefaults() }
	file := fs.String("file", "", "workflow definition JSON")
	editsFile := fs.String("edits", "", "JSON array of edits")
	defDir := fs.String("definitions", "", "directory of definition JSON files holding the agents the workflow calls")
	roles := fs.String("roles", "", "comma-separated roles an approval may name besides those the definition already uses")
	out := fs.String("out", "", "write the definition with the edited code here")
	tenant := fs.String("tenant", "", "tenant id: edit the stored workflow in the database")
	def := fs.String("definition", "", "with --tenant: the workflow to edit")
	version := fs.Int("version", 0, "with --tenant: the version you read")
	codeHash := fs.String("code-hash", "", "with --tenant: the code hash of the diagram you read")
	caseID := fs.String("case", "", "with --tenant: continue this case instead of opening one")
	idemKey := fs.String("idempotency-key", "", "with --tenant: a retry with this key and the same edits returns the first answer")
	packs := fs.String("authoring-packs", "", authoringPacksUsage)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return exitSimUsage
	}
	usageErr := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "workflow diagram edit: "+format+"\n", a...)
		return exitSimUsage
	}
	switch {
	case fs.NArg() > 0:
		return usageErr("unexpected argument %q", fs.Arg(0))
	case *file != "" && *tenant != "":
		return usageErr("--file (offline) and --tenant (database) exclude each other")
	case *tenant != "":
		return runDiagramEditOnline(ctx, usageErr, stdout, stderr, opts, onlineEdit{
			tenant: *tenant, def: *def, version: *version, hash: *codeHash, caseID: *caseID, editsFile: *editsFile,
			offlineFlags: *defDir != "" || *roles != "" || *out != "", idemKey: *idemKey, packs: *packs, packsSet: flagSet(fs, "authoring-packs")})
	case *file == "" || *editsFile == "":
		return usageErr("--file and --edits are required")
	case *def != "" || *version != 0 || *codeHash != "" || *caseID != "" || *idemKey != "" || flagSet(fs, "authoring-packs"):
		return usageErr("--definition, --version, --code-hash, --case, --idempotency-key and --authoring-packs apply to --tenant")
	}

	raw, err := os.ReadFile(*file)
	if err != nil {
		return usageErr("%v", err)
	}
	d, err := parseDefinitionFile(raw, *file, dirOf(*file))
	if err != nil {
		return usageErr("%v", err)
	}
	if d.Kind != workflow.KindWorkflow {
		return usageErr("definition %s is an agent, not a workflow", d.ID)
	}
	var edits []diagram.Edit
	eb, err := os.ReadFile(*editsFile)
	if err != nil {
		return usageErr("%v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(eb))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&edits); err != nil {
		return usageErr("%s: %v", *editsFile, err)
	}
	var dirDefs *definitionDir
	if *defDir != "" {
		if dirDefs, err = readDefinitionDir(*defDir); err != nil {
			return usageErr("%v", err)
		}
	}

	if d.Language != "" && d.Language != workflow.LanguageJavaScript {
		return usageErr("%s: it is written in %q; edits in the diagram are only there for JavaScript", *file, d.Language)
	}
	wopts := workflow.Options{Capabilities: opts.Capabilities, Effects: opts.Effects, Languages: opts.Languages}
	dopts := workflow.DiagramOptions(wopts, d, agentDefinitions(d, dirDefs))
	g, err := workflow.DiagramOf(wopts, d, agentDefinitions(d, dirDefs))
	if err != nil {
		return usageErr("%s: %v", *file, err)
	}
	ttl, wait := workflow.EditBounds()
	lim := diagram.EditLimits{Roles: editRoles(g, *roles), MaxTTL: ttl, MaxWait: wait}

	res, err := diagram.Apply(d.Code, dopts, edits, lim)
	if err != nil {
		var ee *diagram.EditError
		if errors.As(err, &ee) {
			fmt.Fprintf(stderr, "workflow diagram edit: refused: edit %d, node %q: %s: %s\n", ee.Index, ee.Node, ee.Code, ee.Message)
			return exitEditRefused
		}
		fmt.Fprintf(stderr, "workflow diagram edit: %v\n", err)
		return 3
	}

	if *out != "" {
		if err := writeEditedDefinition(raw, *out, res.Code); err != nil {
			return usageErr("%v", err)
		}
	}
	io.WriteString(stdout, unifiedDiff("a/"+d.ID, "b/"+d.ID, d.Code, res.Code))
	for _, s := range res.Steps {
		fmt.Fprintf(stderr, "step: %s %s: %s", s.Op, s.Node, s.Label)
		if s.Was != "" || s.Now != "" {
			fmt.Fprintf(stderr, " (%s -> %s)", s.Was, s.Now)
		}
		fmt.Fprintln(stderr)
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(stderr, "warning: %s\n", w)
	}
	olds := make([]string, 0, len(res.Renamed))
	for k := range res.Renamed {
		olds = append(olds, k)
	}
	sort.Strings(olds)
	for _, k := range olds {
		fmt.Fprintf(stderr, "renamed: %s -> %s\n", k, res.Renamed[k])
	}
	return 0
}

type onlineEdit struct {
	tenant, def, hash, caseID, editsFile string
	version                              int
	offlineFlags                         bool
	idemKey, packs                       string
	packsSet                             bool
}

// flagSet is whether the command line gave the flag at all, as against its
// default: an empty --authoring-packs means "none", not "unset".
func flagSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}

func readEdits(path string) ([]diagram.Edit, error) {
	eb, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var edits []diagram.Edit
	dec := json.NewDecoder(bytes.NewReader(eb))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&edits); err != nil {
		return nil, fmt.Errorf("%s: %v", path, err)
	}
	return edits, nil
}

// exitInternal is a failure that is neither a refused request nor a bad command line.
const exitInternal = 3

// reportRefusal prints an engine answer that says no, as a refusal (exit 1)
// with the edit's own code when it has one; anything else is internal.
func reportRefusal(stderr io.Writer, cmd string, err error) int {
	var ee *diagram.EditError
	if errors.As(err, &ee) {
		fmt.Fprintf(stderr, "workflow %s: refused: edit %d, node %q: %s: %s\n", cmd, ee.Index, ee.Node, ee.Code, ee.Message)
		return exitEditRefused
	}
	for _, s := range []error{workflow.ErrState, workflow.ErrForbidden, workflow.ErrNotFound, workflow.ErrInvalid} {
		if errors.Is(err, s) {
			fmt.Fprintf(stderr, "workflow %s: refused: %v\n", cmd, err)
			return exitEditRefused
		}
	}
	fmt.Fprintf(stderr, "workflow %s: %v\n", cmd, err)
	return exitInternal
}

func runDiagramEditOnline(ctx context.Context, usageErr func(string, ...any) int, stdout, stderr io.Writer, opts Options, o onlineEdit) int {
	switch {
	case o.offlineFlags:
		return usageErr("--definitions, --roles and --out apply to --file; the database knows the agents and roles")
	case o.editsFile == "":
		return usageErr("--edits is required")
	case o.hash == "":
		return usageErr("--code-hash is required: the hash of the diagram you read (meta.code_hash of workflow diagram --tenant), or of the case's draft with --case")
	case o.caseID == "" && (o.def == "" || o.version < 1):
		return usageErr("--definition and --version are required to open a case")
	}
	edits, err := readEdits(o.editsFile)
	if err != nil {
		return usageErr("%v", err)
	}
	eng, closeFn, err := adminEngineProposing(ctx, opts, o.packs, o.packsSet)
	if err != nil {
		fmt.Fprintf(stderr, "workflow diagram edit: %v\n", err)
		return exitInternal
	}
	defer closeFn()
	res, err := eng.EditDiagram(ctx, o.tenant, authoringActor(), workflow.DiagramEditSpec{DefinitionID: o.def, BaseVersion: o.version,
		CodeHash: o.hash, CaseID: o.caseID, Edits: edits, Via: workflow.ViaCLI, IdempotencyKey: o.idemKey})
	if err != nil {
		return reportRefusal(stderr, "diagram edit", err)
	}
	fmt.Fprintf(stdout, "case=%s\nedit=%s\ncode_hash=%s\n", res.Case.ID, res.Edit.ID, res.Edit.CodeHash)
	for _, s := range res.Edit.Steps {
		fmt.Fprintf(stdout, "step: %s %s: %s", s.Op, s.Node, s.Label)
		if s.Was != "" || s.Now != "" {
			fmt.Fprintf(stdout, " (%s -> %s)", s.Was, s.Now)
		}
		fmt.Fprintln(stdout)
	}
	for _, w := range res.Edit.Warnings {
		fmt.Fprintf(stdout, "warning: %s\n", w)
	}
	olds := make([]string, 0, len(res.Edit.Renamed))
	for k := range res.Edit.Renamed {
		olds = append(olds, k)
	}
	sort.Strings(olds)
	for _, k := range olds {
		fmt.Fprintf(stdout, "renamed: %s -> %s\n", k, res.Edit.Renamed[k])
	}
	if res.Proposal != nil {
		fmt.Fprintf(stdout, "proposal=%s\n", res.Proposal.ID)
	}
	fmt.Fprintf(stdout, "next: %s\n", res.Next)
	return 0
}

func dirOf(path string) string {
	if i := strings.LastIndexAny(path, `/\`); i >= 0 {
		return path[:i]
	}
	return "."
}

// editRoles is the roles the definition already approves with plus the given
// ones: a role the workflow itself uses is one its tenant evidently has, and
// nothing else can be known offline.
func editRoles(g *diagram.Graph, given string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(r string) {
		if r = strings.TrimSpace(r); r != "" && !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	for _, n := range g.Nodes {
		if n.Type == diagram.KindApproval {
			r, _ := n.Data["role"].(string)
			add(r)
		}
	}
	for _, r := range strings.Split(given, ",") {
		add(r)
	}
	return out
}

// writeEditedDefinition keeps every other field of the file as it was: the
// code goes inline and code_file is dropped, as the two are exclusive.
func writeEditedDefinition(raw []byte, path, code string) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	delete(m, "code_file")
	cb, err := json.Marshal(code)
	if err != nil {
		return err
	}
	m["code"] = cb
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// unifiedDiff is a plain LCS line diff with three lines of context; the code
// is a few hundred lines, so quadratic is fine and no dependency is needed.
func unifiedDiff(from, to, a, b string) string {
	if a == b {
		return ""
	}
	x, y := strings.Split(a, "\n"), strings.Split(b, "\n")
	n, m := len(x), len(y)
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if x[i] == y[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	type op struct {
		c    byte
		text string
	}
	var ops []op
	for i, j := 0, 0; i < n || j < m; {
		switch {
		case i < n && j < m && x[i] == y[j]:
			ops = append(ops, op{' ', x[i]})
			i++
			j++
		case i < n && (j == m || lcs[i+1][j] >= lcs[i][j+1]):
			// Removals first, so a changed line reads as - then + as in diff(1).
			ops = append(ops, op{'-', x[i]})
			i++
		default:
			ops = append(ops, op{'+', y[j]})
			j++
		}
	}
	const ctx = 3
	var sb strings.Builder
	fmt.Fprintf(&sb, "--- %s\n+++ %s\n", from, to)
	// Line numbers of each op in both files, to head the hunks.
	ai, bi := make([]int, len(ops)), make([]int, len(ops))
	for k, i, j := 0, 0, 0; k < len(ops); k++ {
		ai[k], bi[k] = i, j
		if ops[k].c != '+' {
			i++
		}
		if ops[k].c != '-' {
			j++
		}
	}
	for k := 0; k < len(ops); {
		if ops[k].c == ' ' {
			k++
			continue
		}
		start := max(k-ctx, 0)
		end, last := k, k
		for end < len(ops) && end-last <= 2*ctx {
			if ops[end].c != ' ' {
				last = end
			}
			end++
		}
		end = min(last+ctx+1, len(ops))
		var na, nb int
		for _, o := range ops[start:end] {
			if o.c != '+' {
				na++
			}
			if o.c != '-' {
				nb++
			}
		}
		sa, sb2 := ai[start]+1, bi[start]+1
		if na == 0 {
			sa = ai[start]
		}
		if nb == 0 {
			sb2 = bi[start]
		}
		fmt.Fprintf(&sb, "@@ -%d,%d +%d,%d @@\n", sa, na, sb2, nb)
		for _, o := range ops[start:end] {
			sb.WriteByte(o.c)
			sb.WriteString(o.text)
			sb.WriteByte('\n')
		}
		k = end
	}
	return sb.String()
}
