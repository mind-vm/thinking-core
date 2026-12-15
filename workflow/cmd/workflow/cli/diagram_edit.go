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

Applies typed edits (a JSON array of {op, node, ...}, node ids as printed by
workflow diagram) to a workflow's code, offline and without a database. The
diff of the code goes to stdout; the steps, warnings and renamed node ids go
to stderr. --out writes the definition with the edited code inline.

An approval may name only a role the definition already approves with, or one
given by --roles: offline there is no tenant to ask.

exit: 0 applied, 1 refused (the code and reason on stderr), 2 usage

flags:
`

// exitEditRefused is a refusal of the edit itself, as against exitSimUsage for
// a command line that could not be run at all.
const exitEditRefused = 1

func runDiagramEdit(_ context.Context, args []string, stdout, stderr io.Writer, opts Options) int {
	fs := newFlags("diagram edit", stderr)
	fs.Usage = func() { fmt.Fprint(stderr, diagramEditUsage); fs.PrintDefaults() }
	file := fs.String("file", "", "workflow definition JSON")
	editsFile := fs.String("edits", "", "JSON array of edits")
	defDir := fs.String("definitions", "", "directory of definition JSON files holding the agents the workflow calls")
	roles := fs.String("roles", "", "comma-separated roles an approval may name besides those the definition already uses")
	out := fs.String("out", "", "write the definition with the edited code here")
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
	case *file == "" || *editsFile == "":
		return usageErr("--file and --edits are required")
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

	wopts := workflow.Options{Capabilities: opts.Capabilities, Effects: opts.Effects}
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
