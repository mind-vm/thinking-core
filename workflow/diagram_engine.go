package workflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"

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

// DiagramOptions tells the generator what the names in d's script are: the
// agents d pins (agents, by the name the script calls them, for their
// descriptions) and the effects the host registered. Pack functions are not
// listed: the generator finds them in the script (see diagram.kindOf), so no
// capability is built to draw a diagram. The same Options.Effects a worker
// runs with must be given: an effect the server does not know is drawn as a
// plain step.
func DiagramOptions(o Options, d Definition, agents map[string]Definition) diagram.Options {
	opt := diagram.Options{Agents: map[string]diagram.AgentInfo{}, Effects: map[string]bool{}}
	for name := range d.Agents {
		// The output schema is what the Blueprint names an agent's output pins
		// after; the FlowJSON ignores it, so it is no part of the cache key
		// beyond the pinned version the key already holds.
		opt.Agents[name] = diagram.AgentInfo{Description: agents[name].Description, Output: agents[name].OutputSchema}
	}
	for _, p := range d.Packs {
		if _, ok := o.Effects[p]; ok {
			opt.Effects[p] = true
		}
	}
	return opt
}

// DiagramOf generates the graph of a workflow definition without a database:
// the CLI's offline mode and the engine share it. A script the check refuses
// is the author's (ErrInvalidDefinition); a failure of the generator is not.
func DiagramOf(o Options, d Definition, agents map[string]Definition) (*diagram.Graph, error) {
	if d.Kind != KindWorkflow {
		return nil, invalidf("definition %s is an agent, not a workflow", d.ID)
	}
	lang, err := languageOf(&o, d)
	if err != nil {
		return nil, diagramErr(d, err)
	}
	g, err := lang.Diagram(d.Code, DiagramOptions(o, d, agents))
	if err != nil {
		return nil, diagramErr(d, err)
	}
	return g, nil
}

// BlueprintOf is DiagramOf for the Blueprint projection (ADR-0038), with the
// same refusals: the CLI's offline mode and the engine share it.
func BlueprintOf(o Options, d Definition, agents map[string]Definition) (*diagram.Blueprint, error) {
	if d.Kind != KindWorkflow {
		return nil, invalidf("definition %s is an agent, not a workflow", d.ID)
	}
	if err := editable(d); err != nil {
		return nil, err
	}
	bp, err := diagram.BlueprintOf(d.Code, DiagramOptions(o, d, agents))
	if err != nil {
		return nil, diagramErr(d, err)
	}
	return bp, nil
}

// editable refuses what is only there for JavaScript: the Blueprint, and
// changes made in the diagram. Both work on its syntax tree.
func editable(d Definition) error {
	if !inJavaScript(d) {
		return diagramErr(d, fmt.Errorf("it is written in %q; the Blueprint and edits in the diagram are only there for JavaScript", d.Language))
	}
	return nil
}

func diagramErr(d Definition, err error) error {
	if errors.Is(err, diagram.ErrInternal) {
		return fmt.Errorf("workflow: definition %s: %w", d.ID, err)
	}
	return fmt.Errorf("%w: definition %s: %w", ErrInvalidDefinition, d.ID, err)
}

// diagramCacheMax bounds the cache; a flush when it is reached is cheaper than
// tracking recency for something regenerated in milliseconds.
const diagramCacheMax = 256

// renderedDiagram is a graph rendered once. It holds bytes and text, never the
// graph, so what a caller receives cannot be written through into the cache.
type renderedDiagram struct {
	flowjson []byte // the envelope with an empty Meta
	// blueprint is the Blueprint envelope with an empty Meta. It lives in its
	// own cache (Engine.blueprints), not beside the graph: a Blueprint the
	// generator cannot build must not take the FlowJSON down with it, a FlowJSON
	// read pays nothing for it, and no key suffix can collide with a pack name.
	blueprint []byte
	mermaid   string
	// graph is for the engine's own readers that only look at it (the state
	// of an instance, which locates calls in it). Nothing that leaves the
	// engine carries it.
	graph *diagram.Graph
}

type diagramCache struct {
	mu sync.Mutex
	m  map[string]renderedDiagram
}

func (c *diagramCache) get(k string) (renderedDiagram, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.m[k]
	return r, ok
}

func (c *diagramCache) put(k string, r renderedDiagram) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil || len(c.m) >= diagramCacheMax {
		c.m = map[string]renderedDiagram{}
	}
	c.m[k] = r
}

func (e *Engine) diagramOf(ctx context.Context, tenantID, id string, version int) (renderedDiagram, diagram.Meta, error) {
	d, err := e.GetDefinition(ctx, tenantID, id, version)
	if err != nil {
		return renderedDiagram{}, diagram.Meta{}, err
	}
	return e.renderDiagram(ctx, tenantID, d)
}

// renderDiagram renders the diagram of a definition that is already loaded.
func (e *Engine) renderDiagram(ctx context.Context, tenantID string, d Definition) (renderedDiagram, diagram.Meta, error) {
	if d.Kind != KindWorkflow {
		return renderedDiagram{}, diagram.Meta{}, invalidf("definition %s is an agent, not a workflow", d.ID)
	}
	meta := diagram.Meta{Workflow: d.ID, Version: d.Version, CodeHash: d.CodeHash}
	key := diagramKey(tenantID, d)
	if r, ok := e.diagrams.get(key); ok {
		return r, meta, nil
	}
	agents, err := e.pinnedAgents(ctx, tenantID, d)
	if err != nil {
		return renderedDiagram{}, diagram.Meta{}, err
	}
	g, err := DiagramOf(e.opts, d, agents)
	if err != nil {
		return renderedDiagram{}, diagram.Meta{}, err
	}
	raw, err := json.Marshal(g.Envelope(diagram.Meta{}))
	if err != nil {
		return renderedDiagram{}, diagram.Meta{}, err
	}
	r := renderedDiagram{flowjson: raw, mermaid: g.Mermaid(), graph: g}
	e.diagrams.put(key, r)
	return r, meta, nil
}

// diagramKey names what a rendering depends on.
func diagramKey(tenantID string, d Definition) string {
	// The code hash alone is not the key: the same code under other pinned
	// agents has other descriptions, and under other packs naming an effect
	// another node kind. Pinned versions are immutable, so what is read now is
	// what every later read would see.
	names := make([]string, 0, len(d.Agents))
	for n := range d.Agents {
		names = append(names, n)
	}
	sort.Strings(names)
	var key strings.Builder
	key.WriteString(tenantID + "/" + d.CodeHash)
	for _, n := range names {
		key.WriteString("|" + n + "@" + strconv.Itoa(d.Agents[n]))
	}
	// JSON, not a join: a pack named "a,b" must not equal the packs a and b.
	packs, _ := json.Marshal(d.Packs)
	key.WriteString("|" + string(packs))
	return key.String()
}

// pinnedAgents loads the agent versions d pins.
func (e *Engine) pinnedAgents(ctx context.Context, tenantID string, d Definition) (map[string]Definition, error) {
	agents := make(map[string]Definition, len(d.Agents))
	for n, v := range d.Agents {
		a, err := loadDefinition(ctx, e.pool, tenantID, n, v)
		if err != nil {
			return nil, err
		}
		agents[n] = a
	}
	return agents, nil
}

// Diagram is the FlowJSON envelope of one version of a workflow, derived from
// its stored code. Version 0 is the latest published. An API server and the
// workers must be given the same Options.Effects, or the server draws as
// plain steps what the workers deliver as effects. The envelope is the
// caller's own: nothing in it is shared with the cache.
func (e *Engine) Diagram(ctx context.Context, tenantID, id string, version int) (diagram.Envelope, error) {
	r, meta, err := e.diagramOf(ctx, tenantID, id, version)
	if err != nil {
		return diagram.Envelope{}, err
	}
	var env diagram.Envelope
	if err := json.Unmarshal(r.flowjson, &env); err != nil {
		return diagram.Envelope{}, err
	}
	// The cached envelope carries what only the graph knows (diagram_version,
	// warnings); the version it belongs to is this call's.
	env.Meta.Workflow, env.Meta.Version, env.Meta.CodeHash = meta.Workflow, meta.Version, meta.CodeHash
	return env, nil
}

// DiagramMermaid is the same diagram as Mermaid text.
func (e *Engine) DiagramMermaid(ctx context.Context, tenantID, id string, version int) (string, error) {
	r, _, err := e.diagramOf(ctx, tenantID, id, version)
	return r.mermaid, err
}

// Blueprint is the Blueprint envelope (ADR-0038) of one version of a workflow,
// derived from its stored code and cached like Diagram. Version 0 is the
// latest published. The envelope is the caller's own.
func (e *Engine) Blueprint(ctx context.Context, tenantID, id string, version int) (diagram.BlueprintEnvelope, error) {
	d, err := e.GetDefinition(ctx, tenantID, id, version)
	if err != nil {
		return diagram.BlueprintEnvelope{}, err
	}
	if d.Kind != KindWorkflow {
		return diagram.BlueprintEnvelope{}, invalidf("definition %s is an agent, not a workflow", d.ID)
	}
	key := diagramKey(tenantID, d)
	r, ok := e.blueprints.get(key)
	if !ok {
		agents, err := e.pinnedAgents(ctx, tenantID, d)
		if err != nil {
			return diagram.BlueprintEnvelope{}, err
		}
		bp, err := BlueprintOf(e.opts, d, agents)
		if err != nil {
			return diagram.BlueprintEnvelope{}, err
		}
		raw, err := json.Marshal(bp.Envelope(diagram.Meta{}))
		if err != nil {
			return diagram.BlueprintEnvelope{}, err
		}
		r = renderedDiagram{blueprint: raw}
		e.blueprints.put(key, r)
	}
	var env diagram.BlueprintEnvelope
	if err := json.Unmarshal(r.blueprint, &env); err != nil {
		return diagram.BlueprintEnvelope{}, err
	}
	// As in Diagram: the version it belongs to is this call's.
	env.Meta.Workflow, env.Meta.Version, env.Meta.CodeHash = d.ID, d.Version, d.CodeHash
	return env, nil
}
