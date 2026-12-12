package workflow

import (
	"context"
	"fmt"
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
}

func newSpecIndex() *specIndex {
	return &specIndex{classes: map[string]map[sandbox.Class]bool{}}
}

func (x *specIndex) fill(specs []sandbox.FuncSpec) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.classes = map[string]map[sandbox.Class]bool{}
	for _, sp := range specs {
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
