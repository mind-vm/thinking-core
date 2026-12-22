package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/google/uuid"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentloopmem"
	"github.com/mind-vm/thinking-core/agentloopsql"
	"github.com/mind-vm/thinking-core/ext"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/llm/tape"
	"github.com/mind-vm/thinking-core/projectctx"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/skills"
)

// options is one invocation's resolved configuration. Every field maps
// onto either agentloop.Config or the shape of the output, so the flag
// set stays a thin surface over the engine rather than a second
// configuration model.
type options struct {
	model         string
	maxSteps      int
	timeout       time.Duration
	historyWindow int

	// contextWindow is the model's context size in tokens. It is not a
	// setting of its own so much as the input to several: given one,
	// agentloop.ProfileFor derives the token budget, the compaction
	// thresholds, the per-turn log cap, and how much of an AGENTS.md
	// rides in the prompt. Zero leaves every one of them at its engine
	// default, which assumes a frontier-sized window.
	contextWindow int
	session       string
	cwd           string
	db            string
	resume        bool
	ephemeral     bool
	asJSON        bool
	jsonStream    bool
	quiet         bool

	// approve is the raw --approve value; approval is what resolve
	// settles it to, including the default that depends on whether
	// anyone is at the keyboard.
	approve  string
	approval approvalMode

	// noNetwork removes fetch and http, for working on a tree whose
	// contents should not be able to leave the machine.
	noNetwork bool

	// noExec removes exec() entirely; allowExec pre-approves command
	// basenames; allowShell permits the string form of exec().
	noExec     bool
	allowExec  string
	allowShell bool
	execNames  []string

	// mcp holds the raw --mcp values; mcpSpecs is what resolve parses them
	// into, and mcpGrants the "mcp.<server>.*" policy entries --allow-mcp
	// expands to.
	mcp       mcpFlag
	allowMCP  string
	mcpSpecs  []MCPSpec
	mcpGrants []string

	// channel is how scripts travel, "text" or "tool"; see channelFor.
	// Empty until newSession settles it with defaultChannel.
	channel string

	// record and replay name a tape (see llm/tape): record appends every
	// model call of the run to it, replay answers the run from it instead
	// of a provider.
	record string
	replay string
}

// bind registers the shared flags on fs. Every subcommand binds the
// same set so `--model` means the same thing everywhere.
func (o *options) bind(fs *flag.FlagSet) {
	fs.StringVar(&o.model, "model", "", "chat model (default: the client's own, from $OPENAI_CHAT_MODEL)")
	fs.IntVar(&o.maxSteps, "max-steps", 0, "cap LLM round-trips per run (0 = engine default)")
	fs.DurationVar(&o.timeout, "timeout", 0, "wall-clock cap per run (0 = engine default)")
	fs.IntVar(&o.historyWindow, "history-window", 0, "prior steps rehydrated into context (0 = engine default; overrides --context-window's derived value)")
	fs.IntVar(&o.contextWindow, "context-window", 0, "the model's SERVED context size in tokens — sizes the prompt budget, compaction, and log limits to it (0 = assume a large window)")
	fs.StringVar(&o.session, "session", "", "session id to run under (default: generated)")
	fs.StringVar(&o.cwd, "cwd", "", "workspace root for AGENTS.md / SKILL.md discovery (default: current directory)")
	fs.StringVar(&o.db, "db", "", "session database path (default: $AGENTLOOP_DB, else a per-user location)")
	fs.BoolVar(&o.resume, "continue", false, "resume the most recently updated session")
	fs.BoolVar(&o.ephemeral, "ephemeral", false, "keep this session in memory only — nothing is written to the database")
	fs.BoolVar(&o.asJSON, "json", false, "emit newline-delimited JSON events on stdout")
	fs.BoolVar(&o.jsonStream, "json-stream", false, "in --json mode, also emit response_chunk events (script_chunk with --channel tool)")
	fs.BoolVar(&o.quiet, "quiet", false, "suppress the live activity stream on stderr")
	fs.StringVar(&o.approve, "approve", "", "how to answer permission prompts: prompt, auto, or deny (default: prompt at a terminal, deny otherwise)")
	fs.BoolVar(&o.noNetwork, "no-network", false, "remove fetch() and require('http') — the agent can read the workspace but cannot send it anywhere")
	fs.BoolVar(&o.noExec, "no-exec", false, "remove exec() — the agent cannot run commands at all")
	fs.StringVar(&o.allowExec, "allow-exec", "", "comma-separated command names to run without asking, e.g. go,git")
	fs.Var(&o.mcp, "mcp", "an MCP server whose tools become functions: name=command args... (stdio) or name=https://url; repeatable")
	fs.StringVar(&o.allowMCP, "allow-mcp", "", "comma-separated --mcp server names whose tools may change things without asking")
	fs.BoolVar(&o.allowShell, "dangerously-allow-shell", false, "let exec() take a shell string as well as an argv array")
	fs.StringVar(&o.channel, "channel", "", "how the model sends its scripts: text (a code block in the reply) or tool (a native tool call; the model and its host must support them) (default: tool for models measured to do as well with it, else text)")
	fs.StringVar(&o.record, "record", "", "append every model call to this tape file (JSONL), to replay the run later")
	fs.StringVar(&o.replay, "replay", "", "answer model calls from this tape file instead of a provider; fails on a call the tape does not hold")
}

// resolve fills in the defaults that need the process to compute them,
// and rejects combinations that can't mean anything.
func (o *options) resolve() error {
	if o.cwd == "" {
		wd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("cannot determine the working directory: %w", err)
		}
		o.cwd = wd
	}
	if _, err := channelFor(o.channel); err != nil {
		return err
	}
	if o.record != "" && o.replay != "" {
		return errors.New("--record and --replay are two different runs: record against a provider, replay without one")
	}
	if o.jsonStream && !o.asJSON {
		return errors.New("--json-stream has no meaning without --json")
	}
	if o.session != "" && o.resume {
		return errors.New("--session names a session and --continue picks one; use one or the other")
	}
	if o.resume && o.ephemeral {
		return errors.New("--continue resumes a stored session, which --ephemeral has none of")
	}
	if o.db != "" && o.ephemeral {
		return errors.New("--db names a database and --ephemeral writes to none")
	}
	if !o.ephemeral && o.db == "" {
		path, err := defaultDBPath()
		if err != nil {
			return err
		}
		o.db = path
	}
	if o.maxSteps < 0 || o.historyWindow < 0 || o.timeout < 0 || o.contextWindow < 0 {
		return errors.New("--max-steps, --history-window, --timeout and --context-window cannot be negative")
	}

	approval, err := resolveApprovalMode(o.approve, isTerminal(os.Stdin))
	if err != nil {
		return err
	}
	o.approval = approval

	o.execNames = splitList(o.allowExec)
	if o.noExec && (len(o.execNames) > 0 || o.allowShell) {
		return errors.New("--no-exec removes exec() entirely, so there is nothing for --allow-exec or --dangerously-allow-shell to permit")
	}
	return o.resolveMCP()
}

// splitList parses a comma-separated flag value, ignoring empty entries
// so "go,,git" and a trailing comma both mean what they look like.
func splitList(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// answerCheck holds an answer() given over files no command has seen.
func answerCheck(w *ext.ChangeWatch) func(context.Context, agentloop.AnswerCheckInput) (string, error) {
	return func(context.Context, agentloop.AnswerCheckInput) (string, error) { return w.Hint(), nil }
}

// proseCheck does the same for a run that ends in text, which on the tool
// channel two in five do, and holds a text that announces more work.
func proseCheck(w *ext.ChangeWatch, canExec bool) func(context.Context, agentloop.AnswerCheckInput) (string, error) {
	return func(_ context.Context, in agentloop.AnswerCheckInput) (string, error) {
		if hint := w.Hint(); hint != "" && canExec {
			return hint, nil
		}
		return ext.UnfinishedHint(in.Answer), nil
	}
}

// policy is the Policy for this invocation.
//
// The loop installs a zero-value DefaultPolicy when none is configured,
// which is the right shape but cannot carry the command grants
// --allow-exec expresses, so one is built explicitly here.
func (o *options) policy() sandbox.Policy {
	return sandbox.DefaultPolicy{AllowCommands: o.execNames, AllowTools: o.mcpGrants}
}

// grantsFor is where approvals are remembered: the session database, so a
// resumed session does not ask again, or the process's memory for an
// ephemeral run, which forgets them when it ends. One store serves every
// session of the process; grants are scoped by the session id in their key.
func grantsFor(store *agentloopsql.Store) sandbox.GrantStore {
	if store == nil {
		return sandbox.NewMemoryGrants()
	}
	return store
}

// gateFor wires the sandbox's gate for this invocation: who answers an
// approval, and where a yes is remembered.
//
// Under --approve deny nobody is asked, so the policy's own refusal reaches
// the script — the text written for the model — instead of a decline it did
// not earn. Under auto the prompter says yes, and the grant is recorded like
// any other.
//
// Otherwise approvals suspend the script and cliResolver (see resolve.go)
// asks the prompter. The gate records a granted approval in grants as it
// always did; what changed is only that the script is re-run from the cache
// instead of blocked inside the call.
func (o *options) gateFor(p *terminalPrompter, grants sandbox.GrantStore) func(agentloop.BuildContext) (sandbox.GateConfig, error) {
	cfg := sandbox.GateConfig{Grants: grants}
	if o.approval != approvalDeny {
		cfg.Approvals = sandbox.SuspendingApprovals()
	}
	return func(agentloop.BuildContext) (sandbox.GateConfig, error) { return cfg, nil }
}

// resolveApprovalMode settles how permission prompts get answered.
//
// The default depends on whether anyone is there to answer: prompt at a
// terminal, deny otherwise. Denying is the right unattended default — a
// run driven by a script must fail closed rather than block forever on
// an answer nobody will give, and a capability refused is recoverable in
// a way an approval nobody saw is not.
//
// Asking for prompting with no terminal is a usage error rather than a
// silent downgrade: the caller stated an expectation the environment
// cannot meet, and quietly doing something else would hide that.
func resolveApprovalMode(requested string, hasTerminal bool) (approvalMode, error) {
	mode, err := parseApprovalMode(requested)
	if err != nil {
		return "", err
	}
	if mode == "" {
		if hasTerminal {
			return approvalPrompt, nil
		}
		return approvalDeny, nil
	}
	if mode == approvalPrompt && !hasTerminal {
		return "", errors.New("--approve prompt needs a terminal to ask at; use auto or deny when stdin is redirected")
	}
	return mode, nil
}

// configureLogging points the engine's slog output at stderr and quiets
// it down to what a CLI user should see. Without this the default
// handler prints the loop's INFO lines — "installing conservative
// sandbox.DefaultPolicy" and friends — into every invocation.
func configureLogging(o *options) {
	level := slog.LevelWarn
	if o.quiet {
		level = slog.LevelError
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))
}

// defaultDBPath is where sessions live when the invocation does not say.
// AGENTLOOP_DB comes first so a project can pin its own database, then
// the XDG data directory, then whatever the platform calls a per-user
// application directory.
func defaultDBPath() (string, error) {
	if env := os.Getenv("AGENTLOOP_DB"); env != "" {
		return env, nil
	}
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, "agentloop", "sessions.db"), nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("cannot determine where to keep sessions — set --db or AGENTLOOP_DB: %w", err)
	}
	return filepath.Join(dir, "agentloop", "sessions.db"), nil
}

// openStore opens the session database named by o, creating its
// directory if needed.
func openStore(o *options) (*agentloopsql.Store, error) {
	if dir := filepath.Dir(o.db); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("cannot create %s: %w", dir, err)
		}
	}
	return agentloopsql.Open(o.db, nil)
}

// session bundles everything a subcommand needs to run turns: the loop
// itself, the project context to fold into each run, and the id the
// turns share.
type session struct {
	loop      agentloop.Loop
	projectCx string
	id        string

	// store is the durable backing, or nil for an ephemeral session.
	store *agentloopsql.Store

	// root is the workspace handle every file primitive resolves against.
	root *os.Root

	// closers are the --mcp servers to shut down, child processes
	// included.
	closers []io.Closer
}

// close releases the session database, the workspace handle and any MCP
// servers.
func (s *session) close() {
	for _, c := range s.closers {
		_ = c.Close()
	}
	if s.store != nil {
		s.store.Close()
	}
	if s.root != nil {
		s.root.Close()
	}
}

// newSession builds the loop for these options. warn receives non-fatal
// setup problems — a partially readable AGENTS.md tree still yields the
// docs that did load, and that is worth a warning rather than an exit.
//
// in is the reader permission prompts are answered on. It is passed in
// rather than opened here so it can be the SAME reader the chat REPL
// reads messages from: two independent buffered readers over one stdin
// would race for buffered bytes, and an approval prompt would swallow
// the user's next message.
func newSession(o *options, warn func(string), in *bufio.Reader) (*session, error) {
	client, tapeFile, err := o.client()
	if err != nil {
		return nil, err
	}
	if o.channel == "" {
		o.channel = o.defaultChannel(client)
	}
	built := false
	defer func() {
		if !built && tapeFile != nil {
			tapeFile.Close()
		}
	}()

	// Project instructions and skills are layered capabilities: the loop
	// knows nothing about either. The chat surface discovers them and
	// passes one as prompt text and the other as capabilities.
	//
	// InlineBytes only governs RenderCatalog, so setting it here is inert
	// until `sized` switches the render mode below.
	docs, err := projectctx.Loader{InlineBytes: o.profile().ProjectInlineBytes}.Load(o.cwd)
	if err != nil && warn != nil {
		warn(err.Error())
	}
	sk, err := skills.Load(o.cwd)
	if err != nil && warn != nil {
		warn(err.Error())
	}

	sessions, steps, store, id, err := resolveStores(o)
	if err != nil {
		return nil, err
	}

	// The workspace root is opened once and held for the session. os.Root
	// resolves every path against this handle, so ".." and symlinks
	// cannot reach outside it — confinement enforced by the runtime
	// rather than by path arithmetic.
	root, err := os.OpenRoot(o.cwd)
	if err != nil {
		if store != nil {
			store.Close()
		}
		return nil, fmt.Errorf("cannot open the workspace %s: %w", o.cwd, err)
	}

	// Sized runs excerpt the instruction files and let the agent pull the
	// rest with projectGet().
	//
	// Not merely to save tokens: RunRequest.Context is appended to the
	// SYSTEM prompt, and the budget never drops that — it is what
	// carries the script/answer() protocol and the whole tool surface. So
	// an oversized AGENTS.md is not a prompt that gets trimmed, it is a
	// prompt that cannot be sent, and no budget setting rescues it. The
	// excerpt is the only thing that does.
	projectCx := projectctx.Render(docs)
	if o.sized() {
		projectCx = projectctx.RenderCatalog(docs)
	}

	sess := &session{projectCx: projectCx, id: id, store: store, root: root}

	// Approvals are remembered by the gate, per session: chat's /new starts a
	// new session id, so an approval cannot carry across it into a session
	// the user meant to start clean.
	prompter := newTerminalPrompter(in, os.Stderr, o.approval)
	unchecked := &ext.ChangeWatch{}
	caps := buildCapabilities(o, client, prompter.asker(), root, unchecked, warn)
	mcpCaps, closers, err := mcpCapabilities(context.Background(), o)
	if err != nil {
		root.Close()
		if store != nil {
			store.Close()
		}
		return nil, err
	}
	caps = append(caps, mcpCaps...)
	sess.closers = closers
	if tapeFile != nil {
		sess.closers = append(sess.closers, tapeFile)
	}
	caps = append(caps, skills.Capabilities(sk)...)
	if o.sized() {
		// RenderCatalog writes pointers to projectGet(); without these
		// capabilities those pointers name a function that does not exist.
		caps = append(caps, projectctx.Capabilities(docs)...)
	}

	cfg := o.loopConfig(client, caps, sessions, steps, o.gateFor(prompter, grantsFor(store)))
	// Only the terminal path resolves in-call; serve keeps its blocking
	// broker and leaves Resolver nil.
	cfg.Resolver = cliResolver(prompter)
	if !o.noExec {
		// Without exec there is no way to check, so asking for it is noise.
		cfg.AnswerCheck = answerCheck(unchecked)
	}
	cfg.ProseCheck = proseCheck(unchecked, !o.noExec)
	sess.loop = agentloop.New(cfg)
	built = true
	return sess, nil
}

// client is the model the session talks to: the provider, the provider
// behind a tape recorder, or a tape player. A replay needs no key, which is
// what lets a recorded run serve as a test anywhere.
func (o *options) client() (llm.Client, io.Closer, error) {
	if o.replay != "" {
		p, err := tape.Open(o.replay)
		if err != nil {
			return nil, nil, fmt.Errorf("--replay: %w", err)
		}
		// The tools run for real in a replay, and their timings differ.
		p.Normalize = tape.Volatile
		return p, nil, nil
	}
	c, err := llm.NewOpenAI(llm.ConfigFromEnv())
	if err != nil || o.record == "" {
		return c, nil, err
	}
	// Appended, not truncated: chat's /new and --continue extend the same
	// file, and a tape of one session in several pieces is still a tape.
	f, err := os.OpenFile(o.record, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("--record: %w", err)
	}
	rec := tape.NewRecorder(c, f, nil)
	return rec, tapeCloser{f: f, rec: rec, path: o.record}, nil
}

// tapeCloser closes a --record file and says when the tape is incomplete:
// the run itself went on, but a tape missing a call replays a different run.
type tapeCloser struct {
	f    *os.File
	rec  *tape.Recorder
	path string
}

func (t tapeCloser) Close() error {
	err := t.f.Close()
	if werr := t.rec.Err(); werr != nil {
		err = werr
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "agentloop: the tape %s is incomplete: %v\n", t.path, err)
	}
	return err
}

// profile is the context settings --context-window implies. Pure in o,
// so every caller derives the same numbers without them having to be
// threaded around.
//
// With the flag unset this is the zero Profile: its Apply does nothing
// and its byte caps are zero, which every package reads as "use your
// default" — so an unsized run is configured exactly as it was before
// the flag existed.
func (o *options) profile() agentloop.Profile { return agentloop.ProfileFor(o.contextWindow) }

// sized reports whether the user told us the model's context window.
// It gates the settings a profile cannot express as a number — whether
// to compact at all, and whether instruction files are excerpted or
// inlined whole.
func (o *options) sized() bool { return o.contextWindow > 0 }

// loopConfig assembles the engine configuration for one invocation.
//
// Split out of newSession because it is the part worth testing on its
// own: newSession needs a provider, a database and a workspace, while
// what the flags settle is exactly this struct.
func (o *options) loopConfig(client llm.Client, caps []agentloop.Capability, sessions agentloop.SessionStore, steps agentloop.StepStore, gate func(agentloop.BuildContext) (sandbox.GateConfig, error)) agentloop.Config {
	channel, _ := channelFor(o.channel) // checked by resolve
	cfg := agentloop.Config{
		LLM:      client,
		Channel:  channel,
		Sessions: sessions,
		Steps:    steps,
		SandboxBuilder: &agentloop.DefaultSandboxBuilder{
			Capabilities: caps,
			MaxLogBytes:  o.profile().MaxLogBytes,
			Gate:         gate,
		},
		Policy: o.policy(),
		// Open models fall back to their native tool-call markup; running
		// the call they meant beats correcting them, which DeepSeek ignores.
		ReplyAdapter: agentloop.NativeToolCalls,
		// A CLI run works in a workspace, so a reply with no script is a
		// model describing work it has not done; accepted as the answer it
		// reads as success. Correcting it costs a plain question one turn
		// (the model wraps its answer in answer()), which is the cheaper
		// mistake.
		RequireScript: true,
		Model:         o.model,
		MaxIterations: o.maxSteps,
		RunTimeout:    o.timeout,
		HistoryWindow: o.historyWindow,
	}
	if o.sized() {
		// Apply configures a *SummarizingCompactor's thresholds but will
		// not install one, so a sized run has to. Without it the budget
		// would drop old turns that compaction could have kept in
		// summary — the budget only guarantees the request is sendable,
		// it is the compactor that preserves meaning. Summarizing on the
		// same client is right for the local-server case this flag
		// exists for; the library API is where a different summarizer
		// goes.
		//
		// Installed BEFORE Apply, not after: Apply configures whatever
		// compactor it finds, so one installed afterwards would keep the
		// frontier-sized defaults this invocation just said it does not
		// have. No "don't clobber an existing one" guard is needed —
		// loopConfig builds the Config it returns, so there is never one
		// to clobber.
		cfg.Compactor = &agentloop.SummarizingCompactor{LLM: client}
	}
	o.profile().Apply(&cfg)
	// Apply overwrites HistoryWindow with the profile's derived value, so
	// an explicit --history-window is restored afterwards: a number the
	// user typed outranks one the profile inferred.
	if o.historyWindow > 0 {
		cfg.HistoryWindow = o.historyWindow
	}
	return cfg
}

// resolveStores opens the backing stores and settles which session this
// invocation extends: the one named by --session, the most recent one
// under --continue, or a new one.
func resolveStores(o *options) (agentloop.SessionStore, agentloop.StepStore, *agentloopsql.Store, string, error) {
	if o.ephemeral {
		id := o.session
		if id == "" {
			id = uuid.NewString()
		}
		return agentloopmem.NewSessionStore(nil), agentloopmem.NewStepStore(), nil, id, nil
	}

	store, err := openStore(o)
	if err != nil {
		return nil, nil, nil, "", err
	}

	id := o.session
	switch {
	case id != "":
	case o.resume:
		id, err = store.MostRecent(context.Background())
		if err != nil {
			store.Close()
			if errors.Is(err, agentloopsql.ErrNoSession) {
				return nil, nil, nil, "", fmt.Errorf("nothing to continue — no sessions in %s", o.db)
			}
			return nil, nil, nil, "", err
		}
	default:
		id = uuid.NewString()
	}
	return store, store, store, id, nil
}

// newRenderer picks the output shape for these options.
func newRenderer(o *options, stdout, stderr io.Writer) renderer {
	if o.asJSON {
		return &jsonRenderer{out: stdout, errOut: stderr, chunks: o.jsonStream}
	}
	return &humanRenderer{
		out:    stdout,
		errOut: stderr,
		quiet:  o.quiet,
		// Streaming the answer to stderr while also writing it to stdout
		// prints it twice when both are the same terminal. Stream only
		// when stdout is redirected somewhere else — then stderr is the
		// human's live view and stdout is the capture.
		streamAnswer: !o.quiet && !isTerminal(os.Stdout),
	}
}

// exitCodeFor maps a finished run onto the process exit code.
//
// Running out of iterations is reported by the loop as a populated
// result AND an error describing the same fact, so it is checked first:
// treating that error as a generic failure would collapse "the agent
// needed more steps" into "something broke", which is the one
// distinction a caller most wants to act on. Any other error outranks
// the status it came with.
func exitCodeFor(res agentloop.RunResult, err error) int {
	if res.Status == "max_iterations" {
		return exitMaxSteps
	}
	if err != nil {
		return exitError
	}
	if res.Status == "completed" {
		return exitOK
	}
	return exitError
}

// isTerminal reports whether f is a terminal someone could be typing at.
//
// This asks the terminal driver, rather than testing for a character
// device. /dev/null IS a character device, so the cheaper check calls
// `agentloop run < /dev/null` interactive — precisely the unattended
// invocation that must fail closed instead of stopping to ask a question
// nobody will answer.
func isTerminal(f *os.File) bool {
	return term.IsTerminal(int(f.Fd()))
}

// toolChannelModels are the models whose scripts travel as native tool calls
// unless --channel says otherwise. A name gets here by a measurement that
// meets ADR-0040's gate (docs/bench/03-action-channel.md), not by the model
// claiming tool support: hosts of other models have dropped or refused calls.
var toolChannelModels = map[string]bool{
	"glm-5.3-flash":       true,
	"deepseek-v4.1-flash": true,
}

// defaultChannel is the channel of a run started without --channel.
func (o *options) defaultChannel(client llm.Client) string {
	// A tape answers only the prompts it recorded, and the channel shapes
	// every one of them. Following the tape keeps recordings playable when a
	// model joins or leaves the list above.
	if p, ok := client.(*tape.Player); ok {
		if p.OffersTools() {
			return "tool"
		}
		return "text"
	}
	// The tool channel streams the script (script_chunk) but not the reply,
	// and a consumer of --json-stream was promised response_chunk.
	if o.jsonStream {
		return "text"
	}
	if toolChannelModels[modelFamily(modelOr(o.model, llm.ConfigFromEnv().ChatModel))] {
		return "tool"
	}
	return "text"
}

// modelFamily strips what a router puts around a model's name: the vendor
// path before it and a variant or region after it. The rest must match
// exactly. A different spelling is a different host, and one nobody measured.
func modelFamily(id string) string {
	id = id[strings.LastIndex(id, "/")+1:]
	if i := strings.IndexAny(id, ":@"); i >= 0 {
		id = id[:i]
	}
	return strings.ToLower(id)
}

// channelFor reads --channel. Empty is text, for a caller that settles no
// default: serve, whose clients watch the reply stream.
func channelFor(name string) (agentloop.Channel, error) {
	switch name {
	case "", "text":
		return agentloop.ChannelText, nil
	case "tool":
		return agentloop.ChannelTool, nil
	}
	return 0, fmt.Errorf("--channel %q: want text or tool", name)
}
