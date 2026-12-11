package sandbox

import "fmt"

// RequirePack registers the require(name) primitive for CommonJS-
// style module loading inside the sandbox. Modules become loadable
// once a Pack calls Sandbox.AddSkillCode(name, body).
//
// Each require(name) is a gated call with the module name as its target, so
// an application can gate individual modules by name without touching
// sandbox internals.
func RequirePack() Pack {
	return Pack{
		Name:        "require",
		Description: "CommonJS module loading",
		Prompt: `/** CommonJS-style module loader. Loadable: every name declared as a module in this API (e.g. 'http', 'markdown') plus any skill documented in the context above — e.g. const api = require('my-api'). Results are cached per session. */
declare function require(name: string): any;`,
		HelpEntries: map[string]string{
			"require": `require(name) — Load a JavaScript module by name. Returns the module's exports.
  The module code runs as CommonJS: use module.exports or exports.x to export values.
  Results are cached per session.
  Example:
    var utils = require("string-utils")
    var result = utils.capitalize("hello")`,
		},
		Funcs: []FuncSpec{{
			Name:  "require",
			Class: Compute,
			// The module name is a target so a policy can lock down
			// individual skills without parsing Args.
			Targets: func(args []any) []string {
				if len(args) > 0 {
					if name, ok := args[0].(string); ok {
						return []string{name}
					}
				}
				return nil
			},
			Validate: func(c Call) error {
				if c.String(0) == "" {
					return fmt.Errorf("require: module name is required")
				}
				return nil
			},
			Handler: func(c Call) (any, error) {
				s, rt, name := c.Sandbox(), c.Runtime(), c.String(0)

				if cached, ok := s.RequireCacheGet(name); ok {
					return cached, nil
				}
				code, ok := s.SkillCode(name)
				if !ok {
					return nil, fmt.Errorf("require: module %q not found", name)
				}

				// Wrap as CommonJS. The IIFE captures module.exports
				// so the user's body can use either `module.exports`
				// or the shorthand `exports.x` and either lands in
				// the returned value.
				wrapped := fmt.Sprintf(
					"(function() { var module = {exports: {}}; var exports = module.exports;\n%s\n; return module.exports; })()",
					code,
				)
				val, err := rt.RunString(wrapped)
				if err != nil {
					return nil, fmt.Errorf("require(%s): %w", name, err)
				}
				s.RequireCacheSet(name, val)
				return val, nil
			},
		}},
	}
}
