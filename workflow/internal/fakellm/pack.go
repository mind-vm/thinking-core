package fakellm

import (
	"sync/atomic"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
)

// CountingPack is a capability with one function, name(arg), of the given
// class, whose handler only counts how often it really ran. Tests of
// at-least-once machinery read the counter: a call that a re-run replayed
// from the cache leaves it alone, one that ran twice does not.
func CountingPack(name string, class sandbox.Class) (agentloop.Capability, *atomic.Int64) {
	var n atomic.Int64
	return agentloop.Capability{
		Name:        name,
		Description: "counts calls of " + name,
		Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{{
				Name:        name,
				Description: "counts calls of " + name,
				Prompt:      "declare function " + name + "(arg: string): string;",
				Funcs: []sandbox.FuncSpec{{
					Name:  name,
					Class: class,
					Handler: func(c sandbox.Call) (any, error) {
						n.Add(1)
						return "ok:" + c.String(0), nil
					},
				}},
			}}, nil
		},
	}, &n
}

// TargetedPack is CountingPack whose calls name where they are headed: the
// first argument is the call's target, as an email pack's recipient is. A
// policy that looks at Targets has nothing to look at in CountingPack.
func TargetedPack(name string, class sandbox.Class) (agentloop.Capability, *atomic.Int64) {
	var n atomic.Int64
	return agentloop.Capability{
		Name:        name,
		Description: "counts calls of " + name,
		Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{{
				Name:        name,
				Description: "counts calls of " + name,
				Prompt:      "declare function " + name + "(target: string): string;",
				Funcs: []sandbox.FuncSpec{{
					Name:  name,
					Class: class,
					Targets: func(args []any) []string {
						if len(args) > 0 {
							if s, ok := args[0].(string); ok {
								return []string{s}
							}
						}
						return nil
					},
					Handler: func(c sandbox.Call) (any, error) {
						n.Add(1)
						return "ok:" + c.String(0), nil
					},
				}},
			}}, nil
		},
	}, &n
}

// TextPack is a capability with one Read, name(), that returns fixed text, the
// way a mailbox or a web page does. untrusted and sensitive set the flags of
// the same names, so a test can tell a source the taint check must follow
// from one it cannot see.
func TextPack(name, text string, untrusted, sensitive bool) agentloop.Capability {
	return agentloop.Capability{
		Name:        name,
		Description: "returns text from " + name,
		Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{{
				Name:        name,
				Description: "returns text from " + name,
				Prompt:      "declare function " + name + "(): string;",
				Funcs: []sandbox.FuncSpec{{
					Name:      name,
					Class:     sandbox.Read,
					Untrusted: untrusted,
					Sensitive: sensitive,
					Handler:   func(sandbox.Call) (any, error) { return text, nil },
				}},
			}}, nil
		},
	}
}
