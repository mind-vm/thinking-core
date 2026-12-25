package cli

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/mcpserver"
)

// EnvMCPToken carries the principal's token to `workflow mcp`. There is no
// --token flag: argv is visible to every user of the machine in ps.
const EnvMCPToken = "WORKFLOW_MCP_TOKEN"

// EnvUI turns on `serve --ui`, the browser editor at /ui/ (ADR-0039).
const EnvUI = "WORKFLOW_UI"

// EnvMCPHTTP turns on `serve --mcp`.
const EnvMCPHTTP = "WORKFLOW_MCP_HTTP"

// withMCP mounts the MCP endpoint beside the API. It is composed here and not
// in api.New so that the api package stays free of the MCP SDK.
func withMCP(apiHandler http.Handler, eng *workflow.Engine, on bool, origins []string, log *slog.Logger) (http.Handler, error) {
	if !on {
		return apiHandler, nil
	}
	h, err := mcpserver.HTTPHandler(eng, mcpserver.HTTPConfig{Logger: log, AllowedOrigins: origins})
	if err != nil {
		return nil, fmt.Errorf("--mcp-allowed-origins: %w", err)
	}
	mux := http.NewServeMux()
	mux.Handle("/v1/mcp", h)
	mux.Handle("/", apiHandler)
	return mux, nil
}

const mcpUsage = `usage: workflow mcp [--tools read,author] [--authoring-packs a,b] [--token-file FILE]

Serves the engine to an MCP client over stdin and stdout, acting as a principal.
The token comes from $WORKFLOW_MCP_TOKEN or --token-file; the tenant's own token
is refused (create a principal with "workflow principal create").

tools (comma separated, default read,author):
  read       list and inspect definitions, instances (without contents), simulations
  author     the authoring assistant's tools (needs --authoring-packs); no publish
  scenarios  the scenario writer's tools; cannot be combined with read or author
  contents   instance outputs, failures, steps, events, signal payloads, approvals
             (role mcp.contents)
  ops        start, signal, pause, resume and kill instances (role mcp.ops)

Logs are JSON on stderr; stdout carries only the protocol. The command does not
migrate: run "workflow migrate" first. It works no jobs: run "workflow serve"
beside it.
`

func runMCP(ctx context.Context, args []string, stdout, stderr io.Writer, opts Options) error {
	fs := newFlags("mcp", stderr)
	fs.Usage = func() { fmt.Fprint(stderr, mcpUsage) }
	tools := fs.String("tools", strings.Join(mcpserver.DefaultTiers, ","), "tool tiers to offer: read, author, scenarios, contents, ops")
	authoringPacks := fs.String("authoring-packs", "", authoringPacksUsage)
	tokenFile := fs.String("token-file", "", "file holding the principal's token (default $"+EnvMCPToken+")")
	if err := fs.Parse(args); err != nil {
		return err
	}
	authoringSet := false
	fs.Visit(func(f *flag.Flag) { authoringSet = authoringSet || f.Name == "authoring-packs" })
	authoring, err := authoringFor(*authoringPacks, authoringSet, opts)
	if err != nil {
		return err
	}
	token, err := mcpToken(*tokenFile)
	if err != nil {
		return err
	}

	pool, err := connect(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	// Probing beats migrating: this process runs beside a live engine and must
	// not change its schema, but a server on an old schema fails in ways
	// that read as bugs in the tools.
	if _, err := pool.Exec(ctx, `SELECT origin FROM agents LIMIT 0`); err != nil {
		// Only a missing column means "migrate"; a dropped connection or a
		// missing table is a different problem and must read as one.
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "42703" {
			return errors.New("the database schema is behind this binary (no agents.origin); run `workflow migrate`")
		}
		return fmt.Errorf("check the database schema: %w", err)
	}

	log := slog.New(slog.NewJSONHandler(stderr, nil))
	// No Workers and no LLM: this engine only inserts. Proposal checks and
	// queued simulations are worked by `workflow serve`.
	eng, err := workflow.New(workflow.Options{Pool: pool, Logger: log, Capabilities: opts.Capabilities, Effects: opts.Effects, Languages: opts.Languages, Authoring: authoring})
	if err != nil {
		return err
	}
	session, err := newSessionID()
	if err != nil {
		return err
	}
	srv, err := mcpserver.New(ctx, mcpserver.Config{Engine: eng, Token: token, Tools: splitList(*tools), SessionID: session, Logger: log})
	if err != nil {
		return err
	}
	log.Info("mcp session", "session", session)

	in := opts.Stdin
	if in == nil {
		in = os.Stdin
	}
	// The SDK ends the session when the client closes stdin.
	err = srv.Run(ctx, &sdk.IOTransport{Reader: io.NopCloser(in), Writer: nopWriteCloser{stdout}})
	if err != nil && ctx.Err() == nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func mcpToken(file string) (string, error) {
	var raw string
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("--token-file: %w", err)
		}
		raw = string(b)
	} else {
		raw = os.Getenv(EnvMCPToken)
	}
	if raw = strings.TrimSpace(raw); raw == "" {
		return "", fmt.Errorf("no token: set %s or pass --token-file", EnvMCPToken)
	}
	return raw, nil
}

// newSessionID names this process's session in the records it makes
// (origin_ref) and in the log, so an instance can be traced back to a run.
func newSessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }
