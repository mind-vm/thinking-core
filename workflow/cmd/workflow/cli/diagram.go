package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/diagram"
)

const diagramUsage = `usage: workflow diagram --file DEF.json [--definitions DIR] [flags]
       workflow diagram --tenant ID --definition X [--version N] [flags]

Prints the diagram of a workflow, derived from its code. Offline (--file) it
needs no database; --definitions names the directory holding the agents the
workflow calls, whose descriptions the diagram shows. With --tenant it reads
the stored version (default: the latest) from the database.

Functions the host registered (packs, effects) are drawn as what they are only
when this binary was built with them, as the server and the workers must be:
otherwise they are plain steps.

flags:
`

func runDiagram(ctx context.Context, args []string, stdout, stderr io.Writer, opts Options) error {
	fs := newFlags("diagram", stderr)
	fs.Usage = func() { fmt.Fprint(stderr, diagramUsage); fs.PrintDefaults() }
	file := fs.String("file", "", "workflow definition JSON (offline)")
	defDir := fs.String("definitions", "", "directory of definition JSON files holding the agents the workflow calls (offline)")
	tenant, def, version := versionFlags(fs)
	format := fs.String("format", "flowjson", "flowjson, mermaid or blueprint")
	out := fs.String("out", "", "write here instead of stdout")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if *format != "flowjson" && *format != "mermaid" && *format != "blueprint" {
		return fmt.Errorf("--format must be flowjson, mermaid or blueprint, not %q", *format)
	}
	offline, online := *file != "", *tenant != "" || *def != ""
	switch {
	case offline == online:
		return errors.New("give --file (offline), or --tenant and --definition (database), not both and not neither")
	case offline && (*version != 0):
		return errors.New("--version applies to --tenant and --definition; a file has one version")
	case online && (*tenant == "" || *def == ""):
		return errors.New("usage: workflow diagram --tenant ID --definition X [--version N]")
	case online && *defDir != "":
		return errors.New("--definitions applies to --file; the database knows the agents")
	}

	var (
		b   []byte
		err error
	)
	if offline {
		b, err = offlineDiagram(opts, *file, *defDir, *format)
	} else {
		b, err = storedDiagram(ctx, opts, *tenant, *def, *version, *format)
	}
	if err != nil {
		return err
	}
	if *out != "" {
		return os.WriteFile(*out, b, 0o644)
	}
	_, err = stdout.Write(b)
	return err
}

func render(g *diagram.Graph, meta diagram.Meta, format string) ([]byte, error) {
	if format == "mermaid" {
		return []byte(g.Mermaid()), nil
	}
	return indentEnvelope(g.Envelope(meta))
}

func indentEnvelope(env any) ([]byte, error) {
	b, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func offlineDiagram(opts Options, file, dir, format string) ([]byte, error) {
	d, err := readDefinitionFile(file)
	if err != nil {
		return nil, err
	}
	if d.Kind != workflow.KindWorkflow {
		return nil, fmt.Errorf("definition %s is an agent, not a workflow", d.ID)
	}
	var dirDefs *definitionDir
	if dir != "" {
		if dirDefs, err = readDefinitionDir(dir); err != nil {
			return nil, err
		}
	}
	wo := workflow.Options{Capabilities: opts.Capabilities, Effects: opts.Effects, Languages: opts.Languages}
	if format == "blueprint" {
		bp, err := workflow.BlueprintOf(wo, d, agentDefinitions(d, dirDefs))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		return indentEnvelope(bp.Envelope(diagram.Meta{Workflow: d.ID, CodeHash: workflow.CodeHash(d.Code)}))
	}
	g, err := workflow.DiagramOf(wo, d, agentDefinitions(d, dirDefs))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return render(g, diagram.Meta{Workflow: d.ID, CodeHash: workflow.CodeHash(d.Code)}, format)
}

func storedDiagram(ctx context.Context, opts Options, tenant, id string, version int, format string) ([]byte, error) {
	pool, err := connect(ctx)
	if err != nil {
		return nil, err
	}
	defer pool.Close()
	// The host's own effects, so a stored diagram is drawn as the server
	// serves it; no workers are started, so no model is needed.
	eng, err := workflow.New(workflow.Options{Pool: pool, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Capabilities: opts.Capabilities, Effects: opts.Effects, Languages: opts.Languages})
	if err != nil {
		return nil, err
	}
	if format == "mermaid" {
		m, err := eng.DiagramMermaid(ctx, tenant, id, version)
		return []byte(m), err
	}
	if format == "blueprint" {
		env, err := eng.Blueprint(ctx, tenant, id, version)
		if err != nil {
			return nil, err
		}
		return indentEnvelope(env)
	}
	env, err := eng.Diagram(ctx, tenant, id, version)
	if err != nil {
		return nil, err
	}
	return indentEnvelope(env)
}
