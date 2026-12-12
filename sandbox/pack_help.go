package sandbox

import (
	"fmt"
	"strings"
)

// HelpPack provides the in-sandbox help() primitive. Should be
// registered LAST in the pack list so it sees every other pack's
// HelpEntries — the order is the caller's responsibility (e.g.
// DefaultSandboxBuilder), not this pack's.
func HelpPack() Pack {
	return Pack{
		Name:        "help",
		Description: "Primitive discovery",
		// help itself doesn't need system-prompt docs — it's a
		// utility, not a primitive the LLM should reach for first.
		Prompt: "",
		HelpEntries: map[string]string{
			"help": "help(name?) — Show available primitives. Call with a name for details.",
		},
		Funcs: []FuncSpec{{
			Name:  "help",
			Class: Read,
			// Pure: the entries come from the sandbox's own packs, so the
			// answer is the same in a simulation. Handler and Simulate share
			// one function so they cannot drift apart.
			Handler: helpHandler,
			Simulate: func(c Call, _ *SimState) (any, error) {
				return helpHandler(c)
			},
		}},
	}
}

func helpHandler(c Call) (any, error) {
	s := c.Sandbox()
	if c.Len() > 0 && c.Args[0] != nil {
		name := c.String(0)
		if desc, ok := s.HelpEntry(name); ok {
			return desc, nil
		}
		return fmt.Sprintf("Unknown primitive: %s. Call help() for a full list.", name), nil
	}

	var lines []string
	lines = append(lines, "Available primitives:", "")
	for _, e := range s.HelpEntries() {
		firstLine := e.Description
		if idx := strings.Index(e.Description, "\n"); idx > 0 {
			firstLine = e.Description[:idx]
		}
		lines = append(lines, fmt.Sprintf("  %s — %s", e.Name, firstLine))
	}
	lines = append(lines, "", "Call help(name) for detailed help on a specific primitive.")
	return strings.Join(lines, "\n"), nil
}
