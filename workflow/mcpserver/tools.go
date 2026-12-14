package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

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

// allTools is every tool of every tier. A tier that has no file yet
// contributes nothing; New still validates its name and role.
func allTools() []tool {
	return slices.Concat(readTools(), authorTools(), scenariosTools())
}

// add registers one tool whose arguments are In. The input schema comes from
// In, and the SDK refuses a call that does not match it before the handler
// runs. The handler's value goes out as structured content and as the same
// JSON text, for clients that read only one of them.
func add[In any](s *server, srv *sdk.Server, t tool, fn func(ctx context.Context, c caller, in In) (any, error)) {
	ann := &sdk.ToolAnnotations{ReadOnlyHint: t.readOnly}
	if !t.readOnly {
		d := t.destructive
		ann.DestructiveHint = &d
	}
	closed := false
	ann.OpenWorldHint = &closed
	sdk.AddTool(srv, &sdk.Tool{Name: t.name, Description: t.description, Annotations: ann},
		func(ctx context.Context, _ *sdk.CallToolRequest, in In) (res *sdk.CallToolResult, val any, err error) {
			// Neither the SDK nor stdio survives a panic: one bad read would end
			// the client's whole session. A panic is an internal error like any
			// other, logged and not shown.
			defer func() {
				if p := recover(); p != nil {
					res, val, err = nil, nil, s.fail(t.name, fmt.Errorf("panic: %v", p))
				}
			}()
			c, err := s.resolve(ctx, t.name)
			if err != nil {
				return nil, nil, s.fail(t.name, err)
			}
			out, err := fn(ctx, c, in)
			if err != nil {
				return nil, nil, s.fail(t.name, err)
			}
			// Round-trip through JSON so the structured content is exactly what
			// the text says, whatever Go type the handler built.
			raw, err := json.Marshal(out)
			if err != nil {
				return nil, nil, s.fail(t.name, err)
			}
			return nil, json.RawMessage(raw), nil
		})
}
