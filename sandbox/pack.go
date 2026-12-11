package sandbox

// Pack is a self-contained unit of sandbox functionality.
//
// Each pack declares its name (must be unique per Sandbox), one-line
// description, a documentation block inlined into the agent's system
// prompt (this is how the LLM learns what functions are available
// and how to use them), the host functions it binds (Funcs), and an
// Install hook for what is not a host function.
//
// HelpEntries map JS function names to their detailed help text — the
// in-sandbox help(name) primitive reads from here, so the LLM can
// inspect a function it doesn't recognise without a round trip.
type Pack struct {
	// Name identifies the pack (e.g. "search", "fetch", "markdown").
	Name string

	// Description is a one-line summary shown in the skill-listing
	// system primitive.
	Description string

	// SkillType is what this pack reports as in skillList(), one of
	// SkillInfo's documented kinds. Empty means "pack" — the right
	// answer for anything that installs JS functions. A pack that
	// exists only to carry documentation the model retrieves with
	// skillGet(), such as one built from a SKILL.md file, should say
	// "prompt" so the listing does not claim it brings primitives.
	SkillType string

	// Prompt is the detailed documentation inlined into the agent's
	// system prompt — TypeScript-style `declare` lines work well
	// because the model recognises the shape.
	Prompt string

	// HelpEntries maps JS function names to their help text. Surfaced
	// via help(name).
	HelpEntries map[string]string

	// Funcs are the host functions the pack binds. Each goes through the
	// gate (see Sandbox.Func); a pack cannot bind a Go function any other
	// way, so none can skip the policy.
	Funcs []FuncSpec

	// Install runs after Funcs are bound, for what is not a host function:
	// JS-only globals, module code (Sandbox.AddSkillCode), or a function whose
	// presence depends on how the pack was built (it may call Sandbox.Func).
	Install func(s *Sandbox)
}
