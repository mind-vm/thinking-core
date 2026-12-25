// Package cli is the workflow command, as a function. The binary is a thin
// main over Run so that a test can build a variant with extra capabilities
// registered, without the production binary carrying any.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/api"
	"github.com/mind-vm/thinking-core/workflow/internal/memwatch"
	"github.com/mind-vm/thinking-core/workflow/mcpserver"
	"github.com/mind-vm/thinking-core/workflow/migrate"
	"github.com/mind-vm/thinking-core/workflow/ui"
)

// Options is what a build of the command adds to the stock one.
type Options struct {
	// Capabilities are the packs a definition may name. Empty in the stock
	// binary: anything that reaches the host is something an embedder opts
	// into, not something a database row can switch on.
	Capabilities map[string]agentloop.Capability

	// Effects are functions delivered after the phase that called them
	// committed (workflow.Effect). A definition names them in packs, like a
	// capability.
	Effects map[string]workflow.Effect

	// Languages are what a workflow may be written in besides JavaScript
	// (workflow.Options.Languages).
	Languages map[string]workflow.Language

	// Authoring opts the served engine into the assistant of ADR-0034: its
	// packs `author` and `author.scenarios` become known names, and a proposal
	// may name only the packs listed here. Nil in the stock binary, so that a
	// database row cannot switch the assistant on.
	Authoring *workflow.Authoring

	// Stdin is what a command that reads standard input reads; nil is
	// os.Stdin. A server speaking over stdio needs a reader a test can hold.
	Stdin io.Reader
}

// EnvDatabaseURL names the Postgres connection string every command reads.
const EnvDatabaseURL = "WORKFLOW_DATABASE_URL"

const usage = `usage: workflow <command> [flags]

commands:
  migrate                          apply the database schema (River's and ours)
  serve [--role=all|server|worker] run the API, the workers, or both
  mcp [--tools read,author] [--authoring-packs a,b] [--token-file F]
                                   serve the engine to an MCP client over stdio, as a principal
                                   (token in $WORKFLOW_MCP_TOKEN; logs on stderr)
  tenant create --name NAME        create a tenant and print its token (once)
  definition put --tenant ID --file FILE
                                   publish a new version of a definition (an agent,
                                   or a workflow with kind and code_file)
  definition unwatch --tenant ID --definition X --version N
                                   close a version's watch (its next instances are not watched)
  kill --tenant ID --definition X --version N [--hard]
                                   stop every running instance of one version and retire it:
                                   it starts no more, other versions are untouched
  check --file FILE                check a workflow definition offline, without a database
  diagram --file FILE [--definitions DIR] | --tenant ID --definition X [--version N]
          [--format flowjson|mermaid] [--out FILE]
                                   print a workflow's diagram, derived from its code
                                   (offline with --file, or the stored version)
  diagram edit --file DEF.json --edits EDITS.json [--definitions DIR] [--roles a,b] [--out NEW.json]
                                   apply typed edits to a workflow's code offline: the diff on
                                   stdout, steps and renames on stderr; exit 0 applied,
                                   1 refused (with the code), 2 usage
  diagram edit --tenant ID (--definition X --version N | --case C) --code-hash H --edits EDITS.json
          [--idempotency-key K] [--authoring-packs a,b]
                                   the same edits against the stored version, as the administrator
                                   "cli": opens an authoring case (or continues --case) and prints
                                   case, edit, steps, renames and what comes next (exit 0, 1 refused
                                   with the code, 2 usage, 3 internal); --file and --tenant exclude
                                   each other
  simulate --scenario FILE|DIR [--definition FILE] [--policy FILE] [--runs N] [--out FILE]
          [--coverage FILE] [--probe --max-cost-micros N [--parallel N]]
                                   run scenarios offline; exit 0 pass, 1 expectation failed,
                                   2 usage, 3 simulator error
  propose-check --file DEF.json --scenarios DIR --criteria FILE [--definitions DIR] [--policy FILE]
                                   judge a draft as the engine judges a proposal: scenarios,
                                   criteria, coverage, counter-tests; exit 0 ready, 1 blocked,
                                   2 usage, 3 checker error
  triggers list --tenant ID --definition X
                                   a workflow's cron triggers: next slot and the last runs
  triggers next --tenant ID --definition X [-n 5] | --file FILE [-n 5]
                                   the next times each cron trigger fires (offline with --file)
  inbound secret rotate --tenant ID
                                   make the secret that signs incoming webhooks (printed once);
                                   the previous one keeps working for 24 hours
  inbound secret list --tenant ID  the secrets that still verify: id, created, expires
  signal --tenant ID (--instance ID | --workflow X --key K) NAME [payload.json] [--idempotency-key K]
                                   send a signal to a waiting workflow instance, by id or by its key
  shadow --tenant ID --scenario FILE [--definition FILE] [--instance ID]... | [--since 24h [--until T] [--limit N]] [--wait 60s] [--out FILE]
                                   replay real instances through a shadow scenario on the real model
  replay --tenant ID (--scenario FILE | --workflow ID[@V]) [--definition FILE] [--instance ID]... | [--since 24h [--until T] [--limit N]] [--wait 60s] [--out FILE]
                                   run a workflow again over ended instances and say where it leaves their record
                                   (exit 0 matches, 1 left the record, 2 usage, 3 error or --wait ran out)
  tenant shadow-budget --tenant ID (--micros N | --clear)
  tenant probe-budget --tenant ID (--micros N | --clear)
                                   set what the tenant's shadow runs may spend a month
  migrate-instances --tenant ID --workflow X --from N --to M (--dry-run | --apply) [--instance ID]...
                                   move waiting instances of version N onto version M when a
                                   dry run proves the new code makes the calls they already made
  case list|show|confirm|close --tenant ID [--case ID] [--hash H]
                                   authoring cases (ADR-0034): read the criteria, confirm the hash you read
  case propose-edits --tenant ID --case ID [--code-hash H] [--authoring-packs a,b]
                                   propose the draft a diagram edit made (without --code-hash: the
                                   newest edit at that moment, its hash printed first)
  case withdraw --tenant ID --case ID --scenario NAME...
                                   drop carried scenarios before the criteria are confirmed
  proposal list|show|publish|decline --tenant ID [--proposal ID] [--text|--format mermaid] [--reason T]
                                   a proposal's Vorlage, and the person's decision on it
  principal create --tenant ID --name NAME --roles a,b
                                   create a principal and print its token (once)
  principal revoke --tenant ID --name NAME
                                   end a principal's access

environment:
  WORKFLOW_DATABASE_URL   Postgres connection string
  WORKFLOW_AUTHORING_PACKS
                          packs a proposed workflow may name (serve and mcp --authoring-packs)
  WORKFLOW_MCP_TOKEN      the principal's token for the mcp command
  WORKFLOW_MCP_HTTP       1 turns on serve --mcp (the MCP tools at /v1/mcp)
  OPENAI_API_KEY, OPENAI_BASE_URL, OPENAI_CHAT_MODEL, OPENAI_MAX_RETRIES
                          the model workers think with (roles worker, all)
`

// Run executes one command line and returns the exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer, opts Options) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "migrate":
		err = runMigrate(ctx, args[1:], stdout, stderr)
	case "mcp":
		err = runMCP(ctx, args[1:], stdout, stderr, opts)
	case "serve":
		err = runServe(ctx, args[1:], stdout, stderr, opts)
	case "tenant":
		err = runTenant(ctx, args[1:], stdout, stderr)
	case "definition":
		err = runDefinition(ctx, args[1:], stdout, stderr, opts)
	case "kill":
		err = runKill(ctx, args[1:], stdout, stderr)
	case "check":
		err = runCheck(args[1:], stdout, stderr, opts)
	case "diagram":
		if len(args) > 1 && args[1] == "edit" {
			return runDiagramEdit(ctx, args[2:], stdout, stderr, opts)
		}
		err = runDiagram(ctx, args[1:], stdout, stderr, opts)
	case "triggers":
		err = runTriggers(ctx, args[1:], stdout, stderr)
	case "inbound":
		err = runInbound(ctx, args[1:], stdout, stderr)
	case "principal":
		err = runPrincipal(ctx, args[1:], stdout, stderr)
	case "case":
		if len(args) > 1 && (args[1] == "propose-edits" || args[1] == "withdraw") {
			return runCaseEdits(ctx, args[1], args[2:], stdout, stderr, opts)
		}
		err = runCase(ctx, args[1:], stdout, stderr, opts)
	case "proposal":
		err = runProposal(ctx, args[1:], stdout, stderr, opts)
	case "signal":
		err = runSignal(ctx, args[1:], opts.Stdin, stdout, stderr)
	case "migrate-instances":
		err = runMigrateInstances(ctx, args[1:], stdout, stderr, opts)
	case "shadow":
		err = runShadow(ctx, args[1:], stdout, stderr, opts)
	case "replay":
		return runReplay(ctx, args[1:], stdout, stderr, opts)
	case "simulate":
		return runSimulate(ctx, args[1:], stdout, stderr, opts)
	case "propose-check":
		return runProposeCheck(ctx, args[1:], stdout, stderr, opts)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "workflow: unknown command %q\n\n%s", args[0], usage)
		return 2
	}
	switch {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp):
		return 0
	default:
		fmt.Fprintf(stderr, "workflow: %v\n", err)
		return 1
	}
}

func newFlags(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

func connect(ctx context.Context) (*pgxpool.Pool, error) {
	url := os.Getenv(EnvDatabaseURL)
	if url == "" {
		return nil, fmt.Errorf("%s is not set", EnvDatabaseURL)
	}
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect: %w", err)
	}
	return pool, nil
}

func runMigrate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if err := newFlags("migrate", stderr).Parse(args); err != nil {
		return err
	}
	pool, err := connect(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := migrate.Up(ctx, pool); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "schema is up to date")
	return nil
}

// adminEngine is an engine for commands that only read and write rows: no
// workers, so no model is needed.
func adminEngine(ctx context.Context) (*workflow.Engine, func(), error) {
	return adminEngineWith(ctx, Options{})
}

// adminEngineWith is adminEngine for a command that checks a definition's
// packs (a shadow run does, at start): without the host's capabilities and
// effects, a definition the API accepts would be refused here as unknown.
func adminEngineWith(ctx context.Context, opts Options) (*workflow.Engine, func(), error) {
	return newAdminEngine(ctx, opts, false, "", false)
}

// adminEngineProposing is adminEngineWith for the commands that make a
// proposal (a diagram edit may propose at once, case propose-edits does): the
// check holds the draft to the packs the host allows a proposal to name, as
// the server that will run it does. Only these get Authoring: it also lays the
// engine's own "author" packs over the capability map, which a shadow run or a
// replay has no use for and must not resolve.
func adminEngineProposing(ctx context.Context, opts Options, packs string, packsSet bool) (*workflow.Engine, func(), error) {
	return newAdminEngine(ctx, opts, true, packs, packsSet)
}

func newAdminEngine(ctx context.Context, opts Options, proposing bool, packs string, packsSet bool) (*workflow.Engine, func(), error) {
	pool, err := connect(ctx)
	if err != nil {
		return nil, nil, err
	}
	var authoring *workflow.Authoring
	if proposing {
		if authoring, err = authoringFor(packs, packsSet, opts); err != nil {
			pool.Close()
			return nil, nil, err
		}
	}
	eng, err := workflow.New(workflow.Options{Pool: pool, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Capabilities: opts.Capabilities, Effects: opts.Effects, Languages: opts.Languages, Authoring: authoring})
	if err != nil {
		pool.Close()
		return nil, nil, err
	}
	return eng, pool.Close, nil
}

func runTenant(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "shadow-budget" {
		return runShadowBudget(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "probe-budget" {
		return runProbeBudget(ctx, args[1:], stdout, stderr)
	}
	if len(args) == 0 || args[0] != "create" {
		return errors.New("usage: workflow tenant create --name NAME\n       workflow tenant shadow-budget --tenant ID (--micros N | --clear)\n       workflow tenant probe-budget --tenant ID (--micros N | --clear)")
	}
	fs := newFlags("tenant create", stderr)
	name := fs.String("name", "", "tenant name")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *name == "" {
		return errors.New("tenant create needs --name")
	}
	eng, closeFn, err := adminEngine(ctx)
	if err != nil {
		return err
	}
	defer closeFn()
	t, token, err := eng.CreateTenant(ctx, *name)
	if err != nil {
		return err
	}
	// The token goes to stdout alone so a script can capture it; the rest is
	// for the person at the terminal, and the token cannot be shown again.
	fmt.Fprintf(stderr, "tenant %s created (id %s). The token below is shown once: only its hash is stored.\n", t.Name, t.ID)
	fmt.Fprintf(stdout, "id=%s\ntoken=%s\n", t.ID, token)
	return nil
}

// definitionFile is the JSON a definition is published from. It is the body
// of PUT /v1/definitions/{id} plus the id.
type definitionFile struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Description string `json:"description"`
	// Code is a workflow's script inline; CodeFile names it instead, relative
	// to this file, so the script can be written, linted and read as the
	// JavaScript it is. One of them, not both.
	Code     string `json:"code"`
	CodeFile string `json:"code_file"`
	// Agents are `name` or `name@version`.
	Agents            []string        `json:"agents"`
	Model             string          `json:"model"`
	SystemPrompt      string          `json:"system_prompt"`
	Packs             []string        `json:"packs"`
	AllowIrreversible []string        `json:"allow_irreversible"`
	Limits            workflow.Limits `json:"limits"`
	Pricing           json.RawMessage `json:"pricing"`
	OutputSchema      json.RawMessage `json:"output_schema"`
	// Language is what the code is written in; empty is JavaScript.
	Language string            `json:"language"`
	Triggers workflow.Triggers `json:"triggers"`
	// WatchCount is how many instances of the new version are watched; zero
	// takes the default.
	WatchCount int `json:"watch_count"`
}

func runDefinition(ctx context.Context, args []string, stdout, stderr io.Writer, opts Options) error {
	if len(args) > 0 && args[0] == "unwatch" {
		return runUnwatch(ctx, args[1:], stdout, stderr)
	}
	if len(args) == 0 || args[0] != "put" {
		return errors.New("usage: workflow definition put --tenant ID --file FILE\n       workflow definition unwatch --tenant ID --definition X --version N")
	}
	fs := newFlags("definition put", stderr)
	tenant := fs.String("tenant", "", "tenant id")
	file := fs.String("file", "", "definition JSON file")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *tenant == "" || *file == "" {
		return errors.New("definition put needs --tenant and --file")
	}
	def, err := readDefinitionFile(*file)
	if err != nil {
		return err
	}
	eng, closeFn, err := adminEngineWith(ctx, Options{Languages: opts.Languages})
	if err != nil {
		return err
	}
	defer closeFn()
	d, err := eng.PutDefinition(ctx, *tenant, def)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "definition %s version %d\n", d.ID, d.Version)
	return nil
}

// readDefinitionFile reads a definition file, with a workflow's code from the
// file it names.
func readDefinitionFile(path string) (workflow.Definition, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return workflow.Definition{}, err
	}
	return parseDefinitionFile(raw, path, filepath.Dir(path))
}

// parseDefinitionFile reads a definition's JSON. dir is where code_file is
// found; empty means there is no file to be relative to (a definition inside a
// scenario), where only inline code can be given.
func parseDefinitionFile(raw []byte, path, dir string) (workflow.Definition, error) {
	var df definitionFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&df); err != nil {
		return workflow.Definition{}, fmt.Errorf("%s: %w", path, err)
	}
	if df.ID == "" {
		return workflow.Definition{}, fmt.Errorf("%s: a definition needs an id", path)
	}
	if df.Kind != workflow.KindWorkflow && df.Model == "" {
		return workflow.Definition{}, fmt.Errorf("%s: an agent definition needs an id and a model", path)
	}
	code := df.Code
	switch {
	case df.CodeFile != "" && df.Code != "":
		return workflow.Definition{}, fmt.Errorf("%s: give code or code_file, not both", path)
	case df.CodeFile != "" && dir == "":
		return workflow.Definition{}, fmt.Errorf("%s: code_file names a file, and this definition is not in one; give code", path)
	case df.CodeFile != "":
		b, err := os.ReadFile(filepath.Join(dir, df.CodeFile))
		if err != nil {
			return workflow.Definition{}, fmt.Errorf("%s: code_file: %w", path, err)
		}
		code = string(b)
	}
	agents, err := workflow.ParseAgentRefs(df.Agents)
	if err != nil {
		return workflow.Definition{}, fmt.Errorf("%s: %w", path, err)
	}
	return workflow.Definition{ID: df.ID, Kind: df.Kind, Description: df.Description, Code: code, Language: df.Language, Agents: agents,
		Model: df.Model, SystemPrompt: df.SystemPrompt, Packs: df.Packs, AllowIrreversible: df.AllowIrreversible,
		Limits: df.Limits, Pricing: df.Pricing, WatchCount: df.WatchCount, OutputSchema: df.OutputSchema, Triggers: df.Triggers}, nil
}

// runCheck checks a workflow definition without a database, so a script can
// be linted before it is published. Naming an agent that does not exist is not
// found here: only a publish knows the tenant's definitions.
func runCheck(args []string, stdout, stderr io.Writer, opts Options) error {
	fs := newFlags("check", stderr)
	file := fs.String("file", "", "definition JSON file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *file == "" {
		return errors.New("usage: workflow check --file FILE")
	}
	def, err := readDefinitionFile(*file)
	if err != nil {
		return err
	}
	if def.Kind != workflow.KindWorkflow {
		return fmt.Errorf("%s is an agent definition; check is for workflows (kind \"workflow\")", *file)
	}
	if err := workflow.CheckDefinitionWith(workflow.Options{Languages: opts.Languages}, def); err != nil {
		return fmt.Errorf("%s: %w", *file, err)
	}
	fmt.Fprintf(stdout, "%s: ok (the agents it names are checked when it is published)\n", *file)
	return nil
}

const serveUsage = `Roles:
  all     the API and the workers in one process (default)
  server  the API only. Inserts jobs but works none, so it needs no model.
          It does NOT run the periodic agent sweep, which re-queues agents whose
          job was lost and wakes sleepers: that timer lives in a process with
          workers. Run at least one worker or all process, or that recovery
          never happens.
  worker  the workers only, no HTTP.
`

func runServe(ctx context.Context, args []string, stdout, stderr io.Writer, opts Options) error {
	fs := newFlags("serve", stderr)
	fs.Usage = func() {
		fmt.Fprintf(stderr, "usage: workflow serve [flags]\n\n%s\nflags:\n", serveUsage)
		fs.PrintDefaults()
	}
	role := fs.String("role", "all", "all, server or worker")
	listen := fs.String("listen", ":8080", "address of the HTTP API (roles all, server)")
	workers := fs.Int("workers", 4, "phase jobs run at once (roles all, worker)")
	simWorkers := fs.Int("simulation-workers", 2, "simulated runs worked at once, beside the phase workers (roles all, worker)")
	doMigrate := fs.Bool("migrate", true, "apply the schema before starting")
	phaseTimeout := fs.Duration("phase-timeout", 0, "cap on one phase (default 5m)")
	phaseWindow := fs.Duration("phase-window", 0, "no phase starts after a job has run this long (default 60s)")
	jobTimeout := fs.Duration("job-timeout", 0, "cap on one job, above phase-window + phase-timeout (default 10m)")
	rescueAfter := fs.Duration("rescue-after", 0, "a running job older than this is taken from its presumed-dead worker, above job-timeout (default job-timeout + 1m)")
	grace := fs.Duration("shutdown-timeout", 30*time.Second, "how long running phases may finish after SIGTERM")
	authoringPacks := fs.String("authoring-packs", "", authoringPacksUsage)
	memLimit := fs.Uint64("memory-limit", 0, "bytes of memory the worker may use before it exits (roles all, worker); 0 reads the container's cgroup limit")
	mcpHTTP := fs.Bool("mcp", os.Getenv(EnvMCPHTTP) == "1", "also serve the MCP tools at /v1/mcp, one principal per bearer token (roles all, server; $"+EnvMCPHTTP+"=1)")
	uiOn := fs.Bool("ui", os.Getenv(EnvUI) == "1", "also serve the browser editor at /ui/ (roles all, server; $"+EnvUI+"=1)")
	mcpOrigins := fs.String("mcp-allowed-origins", "", "comma separated origins (scheme://host[:port]) admitted when a request carries an Origin header: same-origin pages and non-browser clients; any other Origin is refused and there is no CORS, so cross-origin browser pages are not supported")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var serveAPI, work bool
	switch *role {
	case "all":
		serveAPI, work = true, true
	case "server":
		serveAPI = true
	case "worker":
		work = true
	default:
		return fmt.Errorf("--role must be all, server or worker, not %q", *role)
	}
	if *uiOn && !serveAPI {
		return errors.New("--ui mounts on the API listener: use --role all or server")
	}
	if *mcpHTTP && !serveAPI {
		return errors.New("--mcp mounts on the API listener: use --role all or server")
	}
	if *mcpHTTP {
		// Before the database and the listener: a typo should cost nothing.
		if err := mcpserver.ValidateAllowedOrigins(splitList(*mcpOrigins)); err != nil {
			return fmt.Errorf("--mcp-allowed-origins: %w", err)
		}
	}

	authoringSet := false
	fs.Visit(func(f *flag.Flag) { authoringSet = authoringSet || f.Name == "authoring-packs" })
	authoring, err := authoringFor(*authoringPacks, authoringSet, opts)
	if err != nil {
		return err
	}

	log := slog.New(slog.NewJSONHandler(stderr, nil))
	pool, err := connect(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	if *doMigrate {
		if err := migrate.Up(ctx, pool); err != nil {
			return err
		}
	}

	eo := workflow.Options{Pool: pool, Logger: log, Capabilities: opts.Capabilities, Effects: opts.Effects, Languages: opts.Languages, Authoring: authoring,
		PhaseTimeout: *phaseTimeout, PhaseWindow: *phaseWindow, JobTimeout: *jobTimeout, RescueStuckJobsAfter: *rescueAfter}
	if work {
		client, err := llm.NewOpenAI(llm.ConfigFromEnv())
		if err != nil {
			return err
		}
		eo.LLM, eo.Workers, eo.SimulationWorkers = client, *workers, *simWorkers
	}
	tp, flushTraces := startTracing(ctx, log)
	defer flushTraces()
	eo.TracerProvider = tp
	eng, err := workflow.New(eo)
	if err != nil {
		return err
	}
	if work {
		// Not ctx itself: River treats a cancelled start context as a hard stop,
		// and SIGTERM should let running phases finish (see --shutdown-timeout).
		if err := eng.StartWorker(context.WithoutCancel(ctx)); err != nil {
			return err
		}
		log.Info("workers started", "workers", *workers, "role", *role)
		startMemWatch(ctx, log, eng, *memLimit)
	} else {
		log.Warn("role server runs no workers and no periodic sweep: agents advance only while a worker or all process is running")
	}

	var httpSrv *http.Server
	var hubDone chan struct{}
	stopHub := func() {}
	baseCtx, cancelStreams := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelStreams()
	serveErr := make(chan error, 1)
	if serveAPI {
		hub := api.NewHub(pool, log)
		hubCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		hubDone = make(chan struct{})
		go func() { defer close(hubDone); hub.Run(hubCtx) }()
		stopHub = cancel
		ln, err := net.Listen("tcp", *listen)
		if err != nil {
			stopHub()
			<-hubDone
			return err
		}
		// No WriteTimeout: it would cut every SSE stream at that age.
		handler, err := withMCP(api.New(api.Config{Engine: eng, Pool: pool, Hub: hub, Logger: log}), eng, *mcpHTTP, splitList(*mcpOrigins), log)
		if err != nil {
			_ = ln.Close()
			stopHub()
			<-hubDone
			return err
		}
		if *uiOn {
			handler = ui.Mount(handler)
			log.Info("browser editor", "path", ui.Prefix)
		}
		httpSrv = &http.Server{
			Handler:           handler,
			ReadHeaderTimeout: 10 * time.Second,
			BaseContext:       func(net.Listener) context.Context { return baseCtx },
		}
		fmt.Fprintf(stdout, "listening on %s\n", ln.Addr())
		go func() { serveErr <- httpSrv.Serve(ln) }()
	}

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-serveErr:
	}

	log.Info("shutting down")
	if httpSrv != nil {
		// Streams are open-ended: ending their contexts first is what lets
		// Shutdown finish before its deadline.
		cancelStreams()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = httpSrv.Shutdown(sctx)
		cancel()
		stopHub()
		<-hubDone
	}
	if work {
		sctx, cancel := context.WithTimeout(context.Background(), *grace)
		if err := eng.Stop(sctx); err != nil {
			// Past the grace period a phase is dropped and its job returns to
			// the queue without costing an attempt.
			log.Warn("phases did not finish in time; cancelling them", "error", err)
			cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = eng.StopAndCancel(cctx)
			ccancel()
		}
		cancel()
	}
	if errors.Is(runErr, http.ErrServerClosed) {
		runErr = nil
	}
	return runErr
}

// exit is os.Exit, a variable so a test can observe the watchdog's decision.
var exit = os.Exit

// exitMemory is the status of a worker that left because it neared its memory
// limit, distinct from 1 (an error) so an operator can tell the two apart.
const exitMemory = 3

// startMemWatch ends the process, deliberately, shortly before the kernel
// would do it. limit 0 means whatever the container's cgroup says; with no
// limit anywhere there is nothing to watch.
func startMemWatch(ctx context.Context, log *slog.Logger, eng *workflow.Engine, limit uint64) {
	if limit == 0 {
		l, ok := memwatch.Limit(os.DirFS("/"))
		if !ok {
			return
		}
		limit = l
	}
	memwatch.Apply(limit)
	log.Info("memory watchdog on", "limit_bytes", strconv.FormatUint(limit, 10))
	go memwatch.Watch(ctx, limit, 0.9, memwatch.Sample, func() {
		log.Error("worker memory is near its limit; exiting before the kernel kills it", "limit_bytes", limit)
		// Stop, not StopAndCancel: a phase that is cancelled returns cleanly
		// and is not counted as a crash, and the phase that ate the memory
		// is exactly the one that must be (agents.unfinished_phases).
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = eng.Stop(sctx)
		cancel()
		exit(exitMemory)
	})
}

// versionFlags are the flags that name one version of a definition.
func versionFlags(fs *flag.FlagSet) (tenant, def *string, version *int) {
	return fs.String("tenant", "", "tenant id"), fs.String("definition", "", "definition id"), fs.Int("version", 0, "version number")
}

func runKill(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlags("kill", stderr)
	tenant, def, version := versionFlags(fs)
	hard := fs.Bool("hard", false, "also cancel the phases running now, in every process")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *tenant == "" || *def == "" || *version < 1 {
		return errors.New("usage: workflow kill --tenant ID --definition X --version N [--hard]")
	}
	eng, closeFn, err := adminEngine(ctx)
	if err != nil {
		return err
	}
	defer closeFn()
	n, err := eng.KillVersion(ctx, *tenant, *def, *version, *hard)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "killed %d instances of %s version %d; the version starts no more\n", n, *def, *version)
	return nil
}

func runUnwatch(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlags("definition unwatch", stderr)
	tenant, def, version := versionFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *tenant == "" || *def == "" || *version < 1 {
		return errors.New("usage: workflow definition unwatch --tenant ID --definition X --version N")
	}
	eng, closeFn, err := adminEngine(ctx)
	if err != nil {
		return err
	}
	defer closeFn()
	if err := eng.Unwatch(ctx, *tenant, *def, *version); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%s version %d is no longer watched\n", *def, *version)
	return nil
}
