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
