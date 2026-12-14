package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// tool is one entry of the registry: what a client sees, and how to put it on
// a server. The guard is not here but in toolGuards, so the whole
// authorisation table reads in one place.
type tool struct {
	name        string
	tier        string
	description string
	readOnly    bool
	destructive bool
	install     func(s *server, srv *sdk.Server, t tool)
}

// allTools is every tool of every tier.
func allTools() []tool {
	return slices.Concat(readTools(), authorTools(), scenariosTools(), contentsTools(), opsTools())
}

// add registers one tool whose arguments are In. The input schema comes from
// In, and a call that does not match it is refused before the handler runs.
// The handler's value goes out as structured content and as the same JSON
// text, for clients that read only one of them.
//
// This is sdk.AddTool by hand, for one reason: that function validates
// through a map[string]any and hands the handler the re-encoded result, so a
// number past 2^53 in an input or a payload arrives rounded. The raw handler
// gets the arguments as sent, and a json.RawMessage field keeps them exactly,
// as POST /v1/agents does.
func add[In any](s *server, srv *sdk.Server, t tool, fn func(ctx context.Context, c caller, in In) (any, error)) {
	ann := &sdk.ToolAnnotations{ReadOnlyHint: t.readOnly}
	if !t.readOnly {
		d := t.destructive
		ann.DestructiveHint = &d
	}
	closed := false
	ann.OpenWorldHint = &closed
	// A json.RawMessage field is "any JSON value" to a client, not the array of
	// bytes the default inference would say, which would refuse an object.
	schema, err := jsonschema.For[In](&jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[json.RawMessage](): {},
	}})
	if err != nil {
		panic(fmt.Sprintf("mcpserver: input schema of %s: %v", t.name, err))
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		panic(fmt.Sprintf("mcpserver: input schema of %s: %v", t.name, err))
	}
	fail := func(err error) *sdk.CallToolResult {
		var res sdk.CallToolResult
		res.SetError(err)
		return &res
	}
	srv.AddTool(&sdk.Tool{Name: t.name, Description: t.description, Annotations: ann, InputSchema: schema},
		func(ctx context.Context, req *sdk.CallToolRequest) (res *sdk.CallToolResult, _ error) {
			// Neither the SDK nor stdio survives a panic: one bad read would end
			// the client's whole session. A panic is an internal error like any
			// other, logged and not shown.
			defer func() {
				if p := recover(); p != nil {
					res = fail(s.fail(t.name, fmt.Errorf("panic: %v", p)))
				}
			}()
			args := req.Params.Arguments
			// The values are checked as the schema sees them (floats are fine
			// for that); the handler's copy is decoded from the bytes as sent.
			check := map[string]any{}
			if len(args) > 0 {
				if err := json.Unmarshal(args, &check); err != nil {
					return fail(fmt.Errorf("unmarshaling arguments: %w", err)), nil
				}
			}
			if err := resolved.Validate(&check); err != nil {
				return fail(fmt.Errorf("validating \"arguments\": validating root: %v", err)), nil
			}
			var in In
			if len(args) > 0 {
				if err := json.Unmarshal(args, &in); err != nil {
					return fail(err), nil
				}
			}
			c, err := s.resolve(ctx, req, t.name)
			if err != nil {
				return fail(s.fail(t.name, err)), nil
			}
			out, err := fn(ctx, c, in)
			if err != nil {
				return fail(s.fail(t.name, err)), nil
			}
			// Round-trip through JSON so the structured content is exactly what
			// the text says, whatever Go type the handler built.
			raw, err := json.Marshal(out)
			if err != nil {
				return fail(s.fail(t.name, err)), nil
			}
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: string(raw)}}, StructuredContent: json.RawMessage(raw)}, nil
		})
}
