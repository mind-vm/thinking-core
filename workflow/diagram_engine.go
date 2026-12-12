package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/workflow/diagram"
)

// CodeHash is the hash a workflow version stores as code_hash. It is exported
// so that a diagram, a report and the CLI name a version's code by the one
// function that made the stored value; a second implementation would drift
// the first time the input changes.
func CodeHash(code string) string {
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

// DiagramOptions tells the generator what the names in d's script are, from
// what the host registered (o) and from the agents d pins (agents, by the name
// the script calls them). The same Options a worker runs with must be given:
// an effect the server does not know is drawn as a plain step, and the
// diagram would then differ from the one the worker's host would draw.
func DiagramOptions(o Options, d Definition, agents map[string]Definition) diagram.Options {
	opt := diagram.Options{
		Agents:  map[string]diagram.AgentInfo{},
		Effects: map[string]bool{},
		Packs:   map[string]bool{},
	}
	for name := range d.Agents {
		opt.Agents[name] = diagram.AgentInfo{Description: agents[name].Description}
	}
	caps := map[string]agentloop.Capability{}
	for _, c := range agentloop.DefaultCapabilities(nil, "") {
		caps[c.Name] = c
	}
	for n, c := range o.Capabilities {
		caps[n] = c
	}
	for _, p := range d.Packs {
		if _, ok := o.Effects[p]; ok {
			opt.Effects[p] = true
			continue
		}
		// "ai" is refused in a workflow; leaving it out keeps its calls plain.
		if c, ok := caps[p]; ok && p != "ai" {
			for _, f := range capabilityFuncs(c) {
				opt.Packs[f] = true
			}
		}
	}
	return opt
}

// capabilityFuncs lists the functions a capability binds by building it with
// nothing: a capability closes over what it needs when it is constructed, so
// the names do not depend on a run. A Build that fails or panics without a run
// contributes nothing, which draws its calls as plain steps rather than
// refusing the diagram.
func capabilityFuncs(c agentloop.Capability) (names []string) {
	defer func() {
		if recover() != nil {
			names = nil
		}
	}()
	if c.Build == nil {
		return nil
	}
	packs, err := c.Build(agentloop.BuildContext{Ctx: context.Background()})
	if err != nil {
		return nil
	}
	for _, p := range packs {
		for _, f := range p.Funcs {
			names = append(names, f.Name)
		}
	}
	return names
}

// DiagramOf generates the graph of a workflow definition without a database:
// the CLI's offline mode and the engine share it.
func DiagramOf(o Options, d Definition, agents map[string]Definition) (*diagram.Graph, error) {
	if d.Kind != KindWorkflow {
		return nil, invalidf("definition %s is an agent, not a workflow", d.ID)
	}
	g, err := diagram.Generate(d.Code, DiagramOptions(o, d, agents))
	if err != nil {
		return nil, fmt.Errorf("%w: definition %s: %w", ErrInvalidDefinition, d.ID, err)
	}
	return g, nil
}

// diagramCacheMax bounds the cache; a flush when it is reached is cheaper than
// tracking recency for something regenerated in milliseconds.
const diagramCacheMax = 256

type diagramCache struct {
	mu sync.Mutex
	m  map[string]*diagram.Graph
}

func (c *diagramCache) get(k string) *diagram.Graph {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[k]
}

func (c *diagramCache) put(k string, g *diagram.Graph) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil || len(c.m) >= diagramCacheMax {
		c.m = map[string]*diagram.Graph{}
	}
	c.m[k] = g
}

// DiagramGraph is Diagram before the rendering: the graph and the meta of the
// version it was derived from, so a caller can serve FlowJSON or Mermaid.
// Version 0 is the latest published.
func (e *Engine) DiagramGraph(ctx context.Context, tenantID, id string, version int) (*diagram.Graph, diagram.Meta, error) {
	d, err := e.GetDefinition(ctx, tenantID, id, version)
	if err != nil {
		return nil, diagram.Meta{}, err
	}
	if d.Kind != KindWorkflow {
		return nil, diagram.Meta{}, invalidf("definition %s is an agent, not a workflow", d.ID)
	}
	meta := diagram.Meta{Workflow: d.ID, Version: d.Version, CodeHash: d.CodeHash}
	// The code hash alone is not the key: the same code under other pinned
	// agents has other descriptions, and under other packs other node kinds.
	names := make([]string, 0, len(d.Agents))
	for n := range d.Agents {
		names = append(names, n)
	}
	sort.Strings(names)
	var key strings.Builder
	key.WriteString(d.CodeHash)
	for _, n := range names {
		key.WriteString("|" + n + "@" + strconv.Itoa(d.Agents[n]))
	}
	key.WriteString("|" + strings.Join(d.Packs, ","))
	// Pinned versions are immutable, so the description read now is the one
	// every later read would see; tenant scopes the pins.
	k := tenantID + "/" + key.String()
	if g := e.diagrams.get(k); g != nil {
		return g, meta, nil
	}
	agents := make(map[string]Definition, len(names))
	for _, n := range names {
		a, err := loadDefinition(ctx, e.pool, tenantID, n, d.Agents[n])
		if err != nil {
			return nil, diagram.Meta{}, err
		}
		agents[n] = a
	}
	g, err := DiagramOf(e.opts, d, agents)
	if err != nil {
		return nil, diagram.Meta{}, err
	}
	e.diagrams.put(k, g)
	return g, meta, nil
}

// Diagram is the FlowJSON envelope of one version of a workflow, derived from
// its stored code. Version 0 is the latest published. An API server and the
// workers must be given the same Options.Effects, or the server draws as
// plain steps what the workers deliver as effects.
func (e *Engine) Diagram(ctx context.Context, tenantID, id string, version int) (diagram.Envelope, error) {
	g, meta, err := e.DiagramGraph(ctx, tenantID, id, version)
	if err != nil {
		return diagram.Envelope{}, err
	}
	return g.Envelope(meta), nil
}
