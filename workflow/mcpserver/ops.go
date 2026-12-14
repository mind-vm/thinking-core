package mcpserver

import (
	"context"
	"encoding/json"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mind-vm/thinking-core/workflow"
)

// The ops tier moves instances. It starts them, signals them, pauses, resumes
// and kills them: what the HTTP API lets a signaler or the tenant do, behind a
// role of its own because the token that writes code must not steer
// production (ADR-0035).

func opsTools() []tool {
	reg := func(name, desc string, destructive bool, install func(s *server, srv *sdk.Server, t tool)) tool {
		return tool{name: name, tier: TierOps, description: desc, destructive: destructive, install: install}
	}
	return []tool{
		reg("start_instance", "Start an instance of a definition with a JSON input. The input is treated as foreign text, not as something a person said, and the instance records that it was started over MCP by this principal.", false,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.startInstance) }),
		reg("signal", "Send a signal to an instance, addressed by its id or by definition and business key. Names starting authoring. are the engine's own and refused.", false,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.sendSignal) }),
		reg("pause", "Pause an instance where it is. Resume continues it.", false,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.pause) }),
		reg("resume", "Resume a paused instance. It takes no message: what a resume says is a person's text.", false,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.resume) }),
		reg("kill", "End an instance for good. It cannot be undone. A soft kill lets the running phase finish; hard also cancels it now.", true,
			func(s *server, srv *sdk.Server, t tool) { add(s, srv, t, s.kill) }),
	}
}

type startArgs struct {
	Definition string          `json:"definition" jsonschema:"the definition's id"`
	Version    int             `json:"version,omitempty" jsonschema:"a version number; omit for the latest"`
	Input      json.RawMessage `json:"input" jsonschema:"the instance's input, any JSON value including null"`
	Key        string          `json:"key,omitempty" jsonschema:"a business key to signal the instance by later"`
}

func (s *server) startInstance(ctx context.Context, c caller, in startArgs) (any, error) {
	switch {
	case in.Definition == "":
		return nil, clientError("definition is required")
	case in.Version < 0:
		return nil, clientError("version must be 0 (the latest) or a version number")
	case len(in.Input) == 0:
		// Missing is not null: null is an input, absence is a mistake.
		return nil, clientError("input is required (any JSON value, null if there is none)")
	}
	a, err := s.eng.Start(ctx, c.tenant, workflow.StartSpec{
		Definition: in.Definition, Version: in.Version, Input: in.Input, Key: in.Key,
		// What an MCP client sends is a model's text. Foreign makes the engine
		// treat it so (taint, policy, shadow); the origin is only the record.
		Foreign: true, Origin: workflow.OriginMCP, OriginRef: s.sessionID, StartedBy: c.actor.Name,
	})
	if err != nil {
		return nil, err
	}
	return viewOf(a), nil
}

type signalArgs struct {
	Instance       string          `json:"instance,omitempty" jsonschema:"the instance id; or give definition and key instead"`
	Definition     string          `json:"definition,omitempty" jsonschema:"with key, addresses an instance by its business key"`
	Key            string          `json:"key,omitempty"`
	Name           string          `json:"name" jsonschema:"1 to 64 letters, digits, _ . or -"`
	Payload        json.RawMessage `json:"payload,omitempty" jsonschema:"a JSON object; default {}"`
	IdempotencyKey string          `json:"idempotency_key,omitempty" jsonschema:"makes a retry the same signal"`
}

func (s *server) sendSignal(ctx context.Context, c caller, in signalArgs) (any, error) {
	if in.Instance != "" && !uuidRe.MatchString(in.Instance) {
		return nil, workflow.ErrNotFound
	}
	spec := workflow.SignalSpec{InstanceID: in.Instance, Definition: in.Definition, Key: in.Key, Name: in.Name,
		IdempotencyKey: in.IdempotencyKey, Source: "api", By: c.actor}
	spec.Payload = in.Payload
	sig, err := s.eng.Signal(ctx, c.tenant, spec)
	if err != nil {
		return nil, err
	}
	delivered := sig.Delivered
	if sig.Duplicate {
		delivered = sig.ConsumedAt != nil
	}
	return map[string]any{"id": sig.ID, "instance_id": sig.InstanceID, "name": sig.Name, "delivered": delivered, "duplicate": sig.Duplicate}, nil
}

type killArgs struct {
	ID   string `json:"id" jsonschema:"the instance id"`
	Hard bool   `json:"hard,omitempty" jsonschema:"also cancel the running phase now"`
}

// control runs a state change and answers with the instance as it is after it.
func (s *server) control(ctx context.Context, c caller, id string, do func() error) (any, error) {
	if !uuidRe.MatchString(id) {
		return nil, workflow.ErrNotFound
	}
	if err := do(); err != nil {
		return nil, err
	}
	a, err := s.eng.Get(ctx, c.tenant, id)
	if err != nil {
		return nil, err
	}
	return viewOf(a), nil
}

func (s *server) pause(ctx context.Context, c caller, in idArgs) (any, error) {
	return s.control(ctx, c, in.ID, func() error { return s.eng.Pause(ctx, c.tenant, in.ID) })
}

func (s *server) resume(ctx context.Context, c caller, in idArgs) (any, error) {
	return s.control(ctx, c, in.ID, func() error { return s.eng.Resume(ctx, c.tenant, in.ID, "") })
}

func (s *server) kill(ctx context.Context, c caller, in killArgs) (any, error) {
	return s.control(ctx, c, in.ID, func() error { return s.eng.Kill(ctx, c.tenant, in.ID, in.Hard) })
}
