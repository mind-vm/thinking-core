package ext

import (
	"fmt"

	"github.com/mind-vm/thinking-core/sandbox"
)

// secretModuleJS is the JS wrapper installed as the `secret` require()
// module. Both `secret(name)` (bare global) and
// `require('secret').get(name)` forward to the internal `_secret_get`
// global registered by SecretPack.
const secretModuleJS = `
exports.get = function(name) { return _secret_get(name); };
exports.secret = function(name) { return _secret_get(name); };
`

// SecretPack exposes a synchronous `secret(name)` primitive that reads a
// decrypted secret by name. It takes a getter callback rather than a
// concrete secrets service so this package stays free of that
// dependency — the application's Capability closes the getter over its
// own secrets backend and the per-session scope.
//
// Every read is a call named "secret"; sandbox.DefaultPolicy asks about it
// unless granted via DefaultPolicy.AllowTools.
//
// Lookup failures (unknown name, decrypt error) surface as a thrown JS
// error so a skill can try/catch; they do not crash the run.
func SecretPack(get func(name string) (string, error)) sandbox.Pack {
	return sandbox.Pack{
		Name:        "secret",
		Description: "Read project secrets by name — secret(name)",
		Prompt: `// --- Secrets ---
/** Read a decrypted project secret by name. Throws if the secret is not set. */
declare function secret(name: string): string;`,
		HelpEntries: map[string]string{
			"secret": `secret(name) — Read a decrypted project secret by name. Returns string; throws if not set.
  Example: var key = secret("STRIPE_API_KEY");`,
		},
		Funcs: []sandbox.FuncSpec{{
			Name: "secret",
			// Behind require('secret') too.
			Aliases: []string{"_secret_get"},
			// A Read, which the default policy singles out by name: what it
			// reads is material the run was not handed.
			Class: sandbox.Read,
			// The name and the value stay out of the event: a trace is read
			// by more people than the secret is.
			Sensitive: true,
			Validate: func(c sandbox.Call) error {
				if c.String(0) == "" {
					return fmt.Errorf("secret: name is required")
				}
				return nil
			},
			Ask:      func(c sandbox.Call) string { return fmt.Sprintf("Allow the agent to read the secret %q?", c.String(0)) },
			GrantKey: func(c sandbox.Call) string { return c.String(0) },
			// Sensitive calls are not cached, so this runs again on a re-run: it
			// only reads, which keeps it idempotent. A seeded value lets a
			// scenario exercise the redaction of a known secret; the default is
			// a placeholder that is plainly not one.
			Simulate: func(c sandbox.Call, st *sandbox.SimState) (any, error) {
				name := c.String(0)
				if v, ok := st.Get("secret/" + name); ok {
					if s, ok := v.(string); ok {
						return s, nil
					}
				}
				return "simulated-secret-" + name, nil
			},
			Handler: func(c sandbox.Call) (any, error) {
				name := c.String(0)
				if get == nil {
					return nil, fmt.Errorf("secret(%q): no secrets backend configured", name)
				}
				val, err := get(name)
				if err != nil {
					return nil, fmt.Errorf("secret(%q): %w", name, err)
				}
				return val, nil
			},
		}},
		Install: func(sb *sandbox.Sandbox) { sb.AddSkillCode("secret", secretModuleJS) },
	}
}
