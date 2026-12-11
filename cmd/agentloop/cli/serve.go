package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/google/uuid"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentrun"
	"github.com/mind-vm/thinking-core/ext"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
)

// cmdServe runs the engine as an HTTP service, so a backend in any language
// can start a run with a POST and read its events as Server-Sent Events.
//
// It is a subcommand rather than a second binary: it shares the LLM
// configuration, the policy and the capability bundle with the CLI, and a
// second binary would be a second thing to release and keep in step.
func cmdServe(argv []string) int {
	var o options
	fs := flag.NewFlagSet("agentloop serve", flag.ContinueOnError)
	configPath := fs.String("config", "", "path to the JSON config file (required)")
	fs.StringVar(&o.model, "model", "", "chat model (default: the client's own, from $OPENAI_CHAT_MODEL)")
	fs.DurationVar(&o.timeout, "timeout", 0, "wall-clock cap per run (0 = engine default)")
	fs.IntVar(&o.historyWindow, "history-window", 0, "prior steps rehydrated into context (0 = engine default)")
	fs.IntVar(&o.contextWindow, "context-window", 0, "the model's SERVED context size in tokens (0 = assume a large window)")
	fs.BoolVar(&o.quiet, "quiet", false, "log errors only")
	if err := fs.Parse(argv); err != nil {
		return exitUsage
	}
	if *configPath == "" || fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "agentloop serve: want --config <file>")
		return exitUsage
	}
	if o.timeout < 0 || o.historyWindow < 0 || o.contextWindow < 0 {
		fmt.Fprintln(os.Stderr, "agentloop serve: --timeout, --history-window and --context-window cannot be negative")
		return exitUsage
	}
	configureLogging(&o)

	cfg, err := loadServeConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "agentloop serve: %s\n", err)
		return exitUsage
	}
	token, warn, err := serveToken(cfg, os.Getenv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "agentloop serve: %s\n", err)
		return exitUsage
	}
	if warn != "" {
		slog.Warn(warn)
	}
	o.maxSteps = cfg.MaxIterations

	client, err := llm.NewOpenAI(llm.ConfigFromEnv())
	if err != nil {
		fmt.Fprintf(os.Stderr, "agentloop serve: %s\n", err)
		return exitUsage
	}
	store, err := openStore(&options{db: cfg.Store})
	if err != nil {
		fmt.Fprintf(os.Stderr, "agentloop serve: %s\n", err)
		return exitUsage
	}
	defer store.Close()

	askTimeout, _ := cfg.askTimeout() // validated when the config was parsed
	broker := agentrun.NewBroker(agentrun.WithAskTimeout(askTimeout))
	approval := newServeApproval(cfg.Approval)
	caps, closeCaps, err := serveCapabilities(cfg, client, o.model, broker, approval, os.Getenv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "agentloop serve: %s\n", err)
		return exitUsage
	}
	defer closeCaps()

	loopCfg := o.loopConfig(client, caps, store, store, serveGate(broker, approval, sandbox.NewMemoryGrants()))
	// loopConfig's policy only knows the CLI's --allow-exec; the file carries
	// the whole of DefaultPolicy.
	loopCfg.Policy = cfg.Policy.policy()

	ctx, stop := signalContext()
	defer stop()
	srv := newServeServer(serveDeps{loop: agentloop.New(loopCfg), store: store, broker: broker, token: token, approval: approval, ctx: ctx})

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		fmt.Fprintf(os.Stderr, "agentloop serve: %s\n", err)
		return exitUsage
	}
	httpSrv := &http.Server{
		Handler: srv.handler(),
		// Header timeout only: a WriteTimeout would cut every event stream
		// that outlives it, and a ReadTimeout every slow upload of context.
		ReadHeaderTimeout: 10 * time.Second,
	}
	// A plain line rather than slog: logging is at Warn for the CLI's sake,
	// and this is the one thing an operator needs to see at startup.
	fmt.Fprintf(os.Stderr, "agentloop serve: http://%s (store %s, auth %t)\n", ln.Addr(), cfg.Store, token != "")

	errc := make(chan error, 1)
	go func() { errc <- httpSrv.Serve(ln) }()

	select {
	case err := <-errc:
		fmt.Fprintf(os.Stderr, "agentloop serve: %s\n", err)
		return exitError
	case <-ctx.Done():
	}

	// Order matters. Runs are cancelled first (ctx is their parent, already
	// done), because an open SSE stream keeps Shutdown waiting for as long as
	// its run lives; once the runs have written their terminal event the
	// streams drain on their own. The store closes last, deferred, after
	// nothing can write to it.
	srv.wait()
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutCtx); err != nil {
		_ = httpSrv.Close()
	}
	return exitOK
}

// policy builds the Policy the file describes.
func (p serveConfigPolicy) policy() sandbox.Policy {
	return sandbox.DefaultPolicy{
		AllowTools:           p.AllowTools,
		URLAllowPrefixes:     p.URLAllowPrefixes,
		AllowCommands:        p.AllowCommands,
		AllowPrivateNetworks: p.AllowPrivateNetworks,
	}
}

// serveRequester builds, for one run, the InputRequester that asks that run's
// caller through the broker, from the BuildContext so nothing closes over a
// session.
//
// Under approval "deny" it is nil, the library's "no human available": a call
// that needs approval is refused with the policy's own reason and no
// input_request is ever emitted. That is where the CLI's `--approve deny` ends
// up too, reused rather than a second notion of declining.
func serveRequester(broker *agentrun.Broker, approval *serveApproval) func(agentloop.BuildContext) (sandbox.InputRequester, error) {
	return func(bc agentloop.BuildContext) (sandbox.InputRequester, error) {
		if approval.denies(bc.SessionID) {
			return nil, nil
		}
		sid, err := uuid.Parse(bc.SessionID)
		if err != nil {
			return nil, fmt.Errorf("session id %q is not a uuid", bc.SessionID)
		}
		return broker.Requester(sid), nil
	}
}

// serveGate wires every run's gate to the broker: an approval becomes an
// `input_request` event the caller answers on POST /v1/runs/{id}/answer, as
// ask() does. A session id that cannot be asked on leaves the run with no one
// to ask, so its approvals are refused with the policy's reason.
func serveGate(broker *agentrun.Broker, approval *serveApproval, grants sandbox.GrantStore) func(agentloop.BuildContext) (sandbox.GateConfig, error) {
	requester := serveRequester(broker, approval)
	return func(bc agentloop.BuildContext) (sandbox.GateConfig, error) {
		cfg := sandbox.GateConfig{Grants: grants}
		if req, err := requester(bc); err == nil {
			cfg.Approvals = sandbox.AskForApproval(req)
		}
		return cfg, nil
	}
}

// serveCapabilities assembles what runs may do, from the file.
//
// It starts from agentloop.DefaultCapabilities and filters, as buildCapabilities
// does, so a capability added to the library still reaches the service. The
// difference from the CLI is who answers a permission question: there is no
// terminal, so an approval (fetch's domain, the workspace's, exec's) goes through
// the broker like ask() does — as an `input_request` event the caller answers
// on POST /v1/runs/{id}/answer. A backend that does not want to be asked
// narrows the policy instead, or runs with approval "deny" (see serveApproval).
func serveCapabilities(cfg *serveConfig, client llm.Client, model string, broker *agentrun.Broker, approval *serveApproval, getenv func(string) string) (caps []agentloop.Capability, closeFn func(), err error) {
	closeFn = func() {}
	requester := serveRequester(broker, approval)

	for _, c := range agentloop.DefaultCapabilities(client, model) {
		// AlwaysOn is the runtime itself (require); everything else is opt-in
		// by name so the file is the whole truth about what a run can do.
		if !c.AlwaysOn && !slices.Contains(cfg.Capabilities, c.Name) {
			continue
		}
		if c.Name == "fetch" {
			c.Build = func(bc agentloop.BuildContext) ([]sandbox.Pack, error) {
				return []sandbox.Pack{sandbox.FetchPack(bc.Ctx)}, nil
			}
		}
		caps = append(caps, c)
	}
	if slices.Contains(cfg.Capabilities, "ask") {
		caps = append(caps, agentloop.Capability{
			Name:        "ask",
			Description: "ask the caller a question and wait for the answer",
			Build: func(bc agentloop.BuildContext) ([]sandbox.Pack, error) {
				// ask() stays defined under "deny" so a script written for an
				// interactive host parses; it throws at once instead of
				// blocking, with advice the model can act on.
				if approval.denies(bc.SessionID) {
					return []sandbox.Pack{sandbox.InputPack(noUserAsker{})}, nil
				}
				req, err := requester(bc)
				if err != nil {
					return nil, err
				}
				return []sandbox.Pack{sandbox.InputPack(req)}, nil
			},
		})
	}

	if cfg.Workspace != nil {
		root, err := os.OpenRoot(cfg.Workspace.Root)
		if err != nil {
			return nil, nil, fmt.Errorf("cannot open the workspace %s: %w", cfg.Workspace.Root, err)
		}
		closeFn = func() { root.Close() }
		caps = append(caps, agentloop.Capability{
			Name:        "workspace",
			Description: "read and change files in the workspace directory",
			Build: func(bc agentloop.BuildContext) ([]sandbox.Pack, error) {
				return []sandbox.Pack{ext.WorkspacePack(bc.Ctx, root, ext.WorkspaceOptions{})}, nil
			},
		})
		if slices.Contains(cfg.Capabilities, "exec") {
			caps = append(caps, agentloop.Capability{
				Name:        "exec",
				Description: "run commands and read their output",
				Build: func(bc agentloop.BuildContext) ([]sandbox.Pack, error) {
					return []sandbox.Pack{ext.ExecPack(bc.Ctx, root, ext.ExecOptions{})}, nil
				},
			})
		}
	}

	for _, oa := range cfg.OpenAPI {
		pack, err := openAPIPack(oa, getenv)
		if err != nil {
			closeFn()
			return nil, nil, err
		}
		caps = append(caps, agentloop.Capability{
			Name:        "openapi:" + pack.Name,
			Description: pack.Description,
			Build:       func(agentloop.BuildContext) ([]sandbox.Pack, error) { return []sandbox.Pack{pack}, nil },
		})
	}

	mcpCaps, closeMCP, err := serveMCP(context.Background(), cfg.MCP, getenv)
	if err != nil {
		closeFn()
		return nil, nil, err
	}
	caps = append(caps, mcpCaps...)
	closeWS := closeFn
	return caps, func() { closeMCP(); closeWS() }, nil
}

// serveMCP opens every configured server once, at startup, and returns one
// capability per server. Opened here rather than in Capability.Build for the
// reason mcpCapabilities gives: a stdio server is a child process, and one per
// run would make every run wait on process start. A server that cannot be
// reached stops the service from coming up rather than failing runs later.
func serveMCP(ctx context.Context, specs []serveConfigMCP, getenv func(string) string) ([]agentloop.Capability, func(), error) {
	if len(specs) == 0 {
		return nil, func() {}, nil
	}
	if hooks.OpenMCP == nil {
		return nil, nil, errors.New("config has an mcp section, but this agentloop does not link the MCP SDK (ADR-0018); " +
			"install github.com/mind-vm/thinking-core/ext/mcp/cmd/agentloop instead")
	}
	var caps []agentloop.Capability
	var closers []io.Closer
	closeAll := func() {
		for _, c := range closers {
			_ = c.Close()
		}
	}
	for _, m := range specs {
		spec := MCPSpec{Name: m.Name, Command: m.Command, URL: m.URL, Env: m.Env}
		for header, env := range m.HeadersEnv {
			v := getenv(env)
			if v == "" {
				closeAll()
				return nil, nil, fmt.Errorf("mcp %s: header %s comes from $%s, which is not set", m.Name, header, env)
			}
			if spec.Headers == nil {
				spec.Headers = map[string]string{}
			}
			spec.Headers[header] = v
		}
		sess, closer, err := hooks.OpenMCP(ctx, spec)
		if err != nil {
			closeAll()
			return nil, nil, fmt.Errorf("mcp %s: %w", m.Name, err)
		}
		closers = append(closers, closer)
		ignore := m.IgnoreReadOnlyHint
		caps = append(caps, agentloop.Capability{
			Name:        "mcp/" + m.Name,
			Description: "tools of the " + m.Name + " MCP server",
			Build: func(bc agentloop.BuildContext) ([]sandbox.Pack, error) {
				pack, err := ext.MCPPack(bc.Ctx, spec.Name, sess, ext.MCPConfig{IgnoreReadOnlyHint: ignore})
				if err != nil {
					return nil, err
				}
				return []sandbox.Pack{pack}, nil
			},
		})
	}
	return caps, closeAll, nil
}

// openAPIPack loads one spec and resolves its header secrets. Both happen at
// startup, not per run: a missing env var or an unparseable spec should stop
// the service from coming up, not fail the first run that needs it.
func openAPIPack(oa serveConfigOpenAPI, getenv func(string) string) (sandbox.Pack, error) {
	spec, err := openapi3.NewLoader().LoadFromFile(oa.Spec)
	if err != nil {
		return sandbox.Pack{}, fmt.Errorf("openapi %s: %w", oa.Spec, err)
	}
	var headers map[string]string
	for header, env := range oa.HeadersEnv {
		v := getenv(env)
		if v == "" {
			return sandbox.Pack{}, fmt.Errorf("openapi %s: header %s comes from $%s, which is not set", oa.Spec, header, env)
		}
		if headers == nil {
			headers = map[string]string{}
		}
		headers[header] = v
	}
	pack, err := ext.OpenAPIPack(spec, ext.OpenAPIConfig{
		Name: oa.Name, Description: oa.Description, BaseURL: oa.BaseURL, Headers: headers, Methods: oa.Methods,
	})
	if err != nil {
		return sandbox.Pack{}, fmt.Errorf("openapi %s: %w", oa.Spec, err)
	}
	return pack, nil
}

// noUserAsker answers every ask() with an error, immediately. The text is what
// the model reads, so it says what to do instead: waiting is not an option and
// retrying the question would just burn another turn.
type noUserAsker struct{}

func (noUserAsker) Request(sandbox.InputRequestData) (any, error) {
	return nil, errors.New("no user is available to answer in this run, so do not ask again: proceed with your best judgement, or finish with answer() using what you have and say what you assumed")
}

// serveApproval decides, per run, whether permission and ask() prompts may
// reach a human. The server default comes from the config; a request can
// tighten it to "deny" but never loosen it, because the operator's choice is
// the ceiling a backend cannot raise.
//
// It is keyed by session id because that is all a Capability's BuildContext
// carries, and a session has at most one live run (startRun enforces it).
type serveApproval struct {
	deny bool

	mu       sync.Mutex
	sessions map[string]bool // live runs that asked for deny
}

func newServeApproval(mode string) *serveApproval {
	return &serveApproval{deny: mode == "deny", sessions: map[string]bool{}}
}

// denies reports whether prompts are off for the run on sessionID. Nil-safe so
// a caller that never configures approval keeps today's asking behaviour.
func (a *serveApproval) denies(sessionID string) bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.deny || a.sessions[sessionID]
}

// begin registers a run's request-level choice and returns its release.
func (a *serveApproval) begin(sessionID string, deny bool) func() {
	if a == nil || !deny {
		return func() {}
	}
	a.mu.Lock()
	a.sessions[sessionID] = true
	a.mu.Unlock()
	return func() {
		a.mu.Lock()
		delete(a.sessions, sessionID)
		a.mu.Unlock()
	}
}

// parseServeApproval validates the config and request spelling; "" is unset.
func parseServeApproval(v string) (string, error) {
	switch v {
	case "", "ask", "deny":
		return v, nil
	}
	return "", fmt.Errorf(`approval must be "ask" or "deny", got %q`, v)
}
