package cli

import (
	"fmt"
	"github.com/mind-vm/thinking-core/agentloop"
	"os"
	"strings"

	"github.com/mind-vm/thinking-core/workflow"
)

// EnvAuthoringPacks names the packs a proposal may name, comma separated. The
// serve workers (which check a proposal) and any process that proposes (the MCP
// server) must be started with the same list: a proposal is checked where it
// is made and again where its check job runs.
const EnvAuthoringPacks = "WORKFLOW_AUTHORING_PACKS"

const authoringPacksUsage = "packs a proposed workflow may name, comma separated; opts the engine into proposals (ADR-0034). Default $" + EnvAuthoringPacks + ", then the build's own list. Each must be a capability or effect of this binary"

// authoringFor decides the engine's Authoring: the flag if it was given, else
// the environment, else what the embedding build set. Nil stays nil, so a
// database row cannot switch the assistant on. Every name must be something
// this binary can run: a typo would otherwise surface only when a check job
// fails, on a worker that is not the process that was misconfigured.
func authoringFor(flagValue string, flagSet bool, opts Options) (*workflow.Authoring, error) {
	var names []string
	// An error says where the bad list came from: a typo in a variable a
	// shell profile exports is not found by reading the command line.
	source := "--authoring-packs"
	switch env, haveEnv := os.LookupEnv(EnvAuthoringPacks); {
	case flagSet:
		names = splitList(flagValue)
	case haveEnv && env != "":
		names = splitList(env)
		source = "$" + EnvAuthoringPacks
	default:
		return opts.Authoring, nil
	}
	// What a workflow can be built with: the default capabilities (never ai,
	// which a workflow does not get; see loopfor.go) and the build's own.
	known := map[string]bool{}
	for _, c := range agentloop.DefaultCapabilities(nil, "") {
		known[c.Name] = c.Name != "ai"
	}
	for n := range opts.Capabilities {
		known[n] = true
	}
	for n := range opts.Effects {
		known[n] = true
	}
	for _, n := range names {
		if !known[n] {
			return nil, fmt.Errorf("%s: %q is not a capability or effect a workflow can use in this binary", source, n)
		}
	}
	a := &workflow.Authoring{Packs: names}
	if opts.Authoring != nil {
		a.Language = opts.Authoring.Language // the build's choice, as the languages are
	}
	return a, nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
