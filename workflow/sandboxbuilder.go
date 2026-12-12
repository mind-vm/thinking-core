package workflow

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
)

// specIndex remembers which classes the functions under each grant name have.
// The engine cannot know them up front: the packs are built per phase from
// host capabilities, so the index is filled from the sandbox they produced.
type specIndex struct {
	mu      sync.Mutex
	classes map[string]map[sandbox.Class]bool
	// sources are the functions whose stored results the taint check reads, by
	// function name (what pack_calls records), not grant name.
	sources map[string]bool
	// stances are the Compute functions that state a simulation stance. Only a
	// Compute that reaches outside the sandbox (ai spends money and sends data
	// out) has one, so it is how a policy tells such a function from sleep.
	stances map[string]bool
}

func newSpecIndex() *specIndex {
	return &specIndex{classes: map[string]map[sandbox.Class]bool{}}
}

func (x *specIndex) fill(specs []sandbox.FuncSpec) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.classes = map[string]map[sandbox.Class]bool{}
	x.sources = map[string]bool{}
	x.stances = map[string]bool{}
	for _, sp := range specs {
		if sp.Class == sandbox.Compute && (sp.Simulate != nil || sp.NoSimulation != "") {
			x.stances[sp.Name] = true
		}
		// An External function reaches outside the process, so what it
		// returns is not the agent's own; Untrusted covers a Read that
		// returns foreign text, which Class alone cannot say.
		if sp.Untrusted || sp.Class == sandbox.External {
			x.sources[sp.Name] = true
		}
		name := sp.GrantName
		if name == "" {
			name = sp.Name
		}
		if x.classes[name] == nil {
			x.classes[name] = map[sandbox.Class]bool{}
		}
		x.classes[name][sp.Class] = true
	}
}

// declaresStance reports whether the function is a Compute that declared a
// simulation stance.
func (x *specIndex) declaresStance(name string) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.stances[name]
}

// taintSources lists, sorted, the functions of this phase's sandbox whose
// results may carry text a third party wrote.
func (x *specIndex) taintSources() []string {
	x.mu.Lock()
	defer x.mu.Unlock()
	out := make([]string, 0, len(x.sources))
	for n := range x.sources {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// reusable reports whether an approval under this grant name may cover a
// later call: only when every function sharing the name is External. A name
// nobody registered, or one shared with a Write, is one-time: failing closed
// costs one more question, failing open lets an old yes cover a new action.
func (x *specIndex) reusable(grantName string) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	cs := x.classes[grantName]
	if len(cs) == 0 {
		return false
	}
	for c := range cs {
		if c != sandbox.External {
			return false
		}
	}
	return true
}

// phaseBuilder is the loop's SandboxBuilder: the core's default one, with the
// gate installed after the packs exist. DefaultSandboxBuilder.Gate runs
// before the sandbox is returned, when the specs that decide which grants are
// reusable are not yet known to the caller.
type phaseBuilder struct {
	inner *agentloop.DefaultSandboxBuilder
	gate  sandbox.GateConfig
	store sandbox.GrantStore
	specs *specIndex
}

func (b *phaseBuilder) Build(ctx context.Context, sess agentloop.Session, scope agentloop.Scope, onEvent sandbox.OnEvent) (*sandbox.Sandbox, func(), error) {
	sb, closeFn, err := b.inner.Build(ctx, sess, scope, onEvent)
	if err != nil {
		return nil, nil, fmt.Errorf("workflow: build sandbox: %w", err)
	}
	b.specs.fill(sb.Specs())
	gate := b.gate
	gate.Grants = onceGrants{store: b.store, specs: b.specs}
	// SetGate replaces the whole gate, caps included, which is why the caps
	// live in b.gate and not only in the inner builder.
	sb.SetGate(gate)
	return sb, closeFn, nil
}
