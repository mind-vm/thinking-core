package sandbox

import (
	"encoding/json"
	"fmt"
)

// SkillInfo describes one entry returned by the skillList() primitive.
// Type is one of "pack" | "module" | "prompt" | "webhook" depending
// on what backs the skill — packs are agentloop's built-ins,
// module/prompt/webhook come from application-supplied skill rows.
type SkillInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Type        string `json:"type"`
}

// SkillDiscoveryPack returns the pack that exposes skillList() and
// skillGet(name). The skills slice is the union of every other pack
// in the sandbox — assemblers (e.g. DefaultSandboxBuilder) build the
// list AFTER the other packs are constructed, then pass it here.
//
// skillList() returns the full slice as a JS array. skillGet(name)
// returns the detailed help text registered for `name`, falling back
// to the SkillInfo.Description when no detailed help was registered.
func SkillDiscoveryPack(skills []SkillInfo) Pack {
	// Coerce nil to an empty slice so json.Marshal returns "[]"
	// rather than "null" — agents call skillList().forEach(...) and
	// a null result would silently crash the JS run.
	if skills == nil {
		skills = []SkillInfo{}
	}

	helpByName := make(map[string]string, len(skills))
	for _, sk := range skills {
		helpByName[sk.Name] = sk.Description
	}

	// Both are pure reads of the pack's own tables, so a simulation answers
	// them with the same code: Handler and Simulate cannot drift apart.
	skillList := func(Call) (any, error) {
		b, _ := json.Marshal(skills)
		var out any
		_ = json.Unmarshal(b, &out)
		return out, nil
	}
	skillGet := func(c Call) (any, error) {
		name := c.String(0)
		if name == "" {
			return nil, fmt.Errorf("skillGet: name is required")
		}
		if desc, ok := c.Sandbox().HelpEntry(name); ok {
			return desc, nil
		}
		if desc, ok := helpByName[name]; ok {
			return desc, nil
		}
		return fmt.Sprintf("Skill %q not found. Call skillList() to see available skills.", name), nil
	}
	pure := func(h func(Call) (any, error)) func(Call, *SimState) (any, error) {
		return func(c Call, _ *SimState) (any, error) { return h(c) }
	}

	return Pack{
		Name:        "skills",
		Description: "Skill discovery",
		Prompt: `// --- Discovery ---

interface SkillInfo { name: string; description: string; type: "pack" | "module" | "prompt" | "webhook" }
/** List all available skills. */
declare function skillList(): SkillInfo[];
/** Get detailed docs for a skill. Call before using unfamiliar skills. */
declare function skillGet(name: string): string;`,
		HelpEntries: map[string]string{
			"skillList": "skillList() — List all available skills. Returns [{name, description, type}].",
			"skillGet":  "skillGet(name) — Get detailed help for a skill. Returns description string.",
		},
		Funcs: []FuncSpec{
			{Name: "skillList", Class: Read, Handler: skillList, Simulate: pure(skillList)},
			{Name: "skillGet", Class: Read, Handler: skillGet, Simulate: pure(skillGet)},
		},
	}
}
