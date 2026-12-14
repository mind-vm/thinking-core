package mcpserver

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/internal/pgtest"
)

// rig is an insert-only engine on its own database: nothing runs behind the
// test's back, so an instance stays exactly where the test put it.
type rig struct {
	t       *testing.T
	pool    *pgxpool.Pool
	eng     *workflow.Engine
	tenant  workflow.Tenant
	adminTk string
	logs    *syncBuf
}

func newRig(t *testing.T) *rig { return newRigWith(t, nil) }

func newRigWith(t *testing.T, mod func(*workflow.Options)) *rig {
	t.Helper()
	pool := pgtest.New(t)
	opts := workflow.Options{Pool: pool, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if mod != nil {
		mod(&opts)
	}
	eng, err := workflow.New(opts)
	if err != nil {
		t.Fatal(err)
	}
	ten, tk, err := eng.CreateTenant(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	return &rig{t: t, pool: pool, eng: eng, tenant: ten, adminTk: tk, logs: &syncBuf{}}
}

func (r *rig) principal(name string, roles ...string) string {
	r.t.Helper()
	_, tk, err := r.eng.CreatePrincipal(context.Background(), r.tenant.ID, name, roles)
	if err != nil {
		r.t.Fatal(err)
	}
	return tk
}

// connect serves the tiers to a client over an in-memory pipe.
func (r *rig) connect(token string, tiers ...string) *sdk.ClientSession {
	r.t.Helper()
	cs, err := r.tryConnect(token, tiers...)
	if err != nil {
		r.t.Fatal(err)
	}
	return cs
}

func (r *rig) tryConnect(token string, tiers ...string) (*sdk.ClientSession, error) {
	ctx := context.Background()
	srv, err := New(ctx, Config{Engine: r.eng, Token: token, Tools: tiers, SessionID: "test-session",
		Logger: slog.New(slog.NewJSONHandler(r.logs, nil))})
	if err != nil {
		return nil, err
	}
	return connectServer(r.t, srv)
}

func connectServer(t *testing.T, srv *sdk.Server) (*sdk.ClientSession, error) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	st, ct := sdk.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		return nil, err
	}
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = cs.Close(); _ = ss.Close() })
	return cs, nil
}

// call returns the tool's text and whether it was an error result.
func call(t *testing.T, cs *sdk.ClientSession, name string, args any) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", name, err)
	}
	if len(res.Content) == 0 {
		t.Fatalf("%s: no content", name)
	}
	text := res.Content[0].(*sdk.TextContent).Text
	if !res.IsError {
		sc, _ := json.Marshal(res.StructuredContent)
		if !jsonEqual(sc, []byte(text)) {
			t.Errorf("%s: structured content and text differ:\n%s\n%s", name, sc, text)
		}
	}
	return text, res.IsError
}

func jsonEqual(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && string(mustJSON(x)) == string(mustJSON(y))
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

func listTools(t *testing.T, cs *sdk.ClientSession) []*sdk.Tool {
	t.Helper()
	var out []*sdk.Tool
	for tool, err := range cs.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, tool)
	}
	return out
}
