// Package agent runs a coding session: one workspace, one conversation, one
// loop per message. It knows no terminal. A host reads a run's Msg channel
// and answers what asks for an answer, so the TUI, the headless command and
// a test are three hosts of the same thing.
package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/mind-vm/gpy"
	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/codeit/config"
	"github.com/mind-vm/thinking-core/codeit/trace"
	"github.com/mind-vm/thinking-core/ext"
	"github.com/mind-vm/thinking-core/projectctx"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/skills"
)

// Store keeps sessions, their steps and what was approved in them.
type Store interface {
	agentloop.SessionStore
	agentloop.StepStore
	sandbox.GrantStore
}

// Config is what a session needs.
type Config struct {
	// Root is the workspace. The file functions cannot leave it; commands
	// start in it and can.
	Root string
	// Home is codeit's own directory, for the user's global AGENTS.md.
	Home      string
	SessionID string
	Store     Store
	Model     config.Resolved
	Mode      Mode
	// Language is what the model writes its scripts in: JavaScript, which is
	// the default, or Python. A session has to be opened with the one it began
	// with.
	Language string
	// AllowCommands are command names that run without asking.
	AllowCommands []string
	// Attended says someone answers Approval and Question. Without it a call
	// that needs a yes is refused, with the reason for the model, and the
	// script has no ask().
	Attended bool
	// Trace records the session; nil records nothing.
	Trace *trace.Log
	// MaxSteps caps the model calls per message; zero is DefaultMaxSteps.
	MaxSteps int
	// AskTokens is how many tokens, cached ones included, a message may use
	// before the person is asked whether to go on; the next questions come at
	// twice as many each time. Zero never asks. It needs Attended.
	AskTokens int
	// MaxTokens ends a message that has used as many, asked or not. The call
	// that crosses it is finished. Zero sets no limit.
	MaxTokens int
}

// DefaultMaxSteps leaves room for a real repository. With 50, runs on
// thinking-core were cut off in the middle of a working fix
// (docs/bench/05-real-bugs.md). Nearly all of a late call is cached prompt.
const DefaultMaxSteps = 120

// runTimeout bounds a run including the time a person takes to answer, so
// the loop's 15 minutes would end a run over lunch.
const runTimeout = 12 * time.Hour

// Agent is one session.
type Agent struct {
	cfg     Config
	root    *os.Root
	context string
	skills  []skills.Skill
	watch   ext.ChangeWatch
	streak  lookStreak
	idle    idleNotes
	changes changes
	cache   sandbox.CallCache
	// language and pool are nil for JavaScript.
	language agentloop.Language
	pool     *gpy.Pool

	mu    sync.Mutex
	mode  Mode
	model config.Resolved
	busy  bool
	runs  int
	// current collects what the running message overwrites; see Undo.
	current     *checkpoint
	checkpoints []*checkpoint
	undone      []string
}

// New opens the workspace. Warnings are what could not be read of its
// instructions and skills; the session works without them.
func New(cfg Config) (*Agent, []string, error) {
	if cfg.Store == nil || cfg.SessionID == "" || cfg.Model.Client == nil {
		return nil, nil, errors.New("agent: Store, SessionID and Model are required")
	}
	if cfg.Mode == "" {
		cfg.Mode = ModeAsk
	}
	if _, err := ParseMode(string(cfg.Mode)); err != nil {
		return nil, nil, err
	}
	if cfg.Language == "" {
		cfg.Language = JavaScript
	}
	if cfg.Language != JavaScript && cfg.Language != Python {
		return nil, nil, fmt.Errorf("unknown language %q: javascript or python", cfg.Language)
	}
	root, err := os.OpenRoot(cfg.Root)
	if err != nil {
		return nil, nil, err
	}
	a := &Agent{cfg: cfg, root: root, mode: cfg.Mode, model: cfg.Model, cache: sandbox.NewMemoryCallCache()}
	if cfg.Language == Python {
		if a.language, a.pool, err = newPython(); err != nil {
			root.Close()
			return nil, nil, err
		}
	}
	var warnings []string
	note := func(err error) {
		if err != nil {
			warnings = append(warnings, err.Error())
		}
	}
	docs, err := instructions(cfg.Root, cfg.Home)
	note(err)
	a.context = projectctx.Render(docs)
	a.skills, err = skills.Load(cfg.Root)
	note(err)
	cfg.Trace.Hide("provider key", cfg.Model.Secret)
	return a, warnings, nil
}

// instructions are the AGENTS.md files, or the CLAUDE.md files of a project
// that has only those. Not both: where both exist one usually points at the
// other, and the model would read everything twice.
func instructions(root, home string) ([]projectctx.Doc, error) {
	docs, err := projectctx.Loader{GlobalDir: home}.Load(root)
	if slices.ContainsFunc(docs, func(d projectctx.Doc) bool { return filepath.Dir(d.Path) != filepath.Clean(home) }) {
		return docs, err
	}
	claude, cerr := projectctx.Loader{FileName: "CLAUDE.md"}.Load(root)
	return append(docs, claude...), errors.Join(err, cerr)
}

// Close releases the workspace.
func (a *Agent) Close() error {
	var err error
	if a.pool != nil {
		err = a.pool.Close(context.Background())
	}
	return errors.Join(err, a.root.Close())
}

// languageName is the language as prose names it.
func (a *Agent) languageName() string {
	if a.language == nil {
		return "JavaScript"
	}
	return a.language.Name()
}

// Mode is the approval mode in force.
func (a *Agent) Mode() Mode {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.mode
}

// SetMode takes effect with the next call, in a running script too.
func (a *Agent) SetMode(m Mode) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.mode = m
}

// Model is the model the next message goes to.
func (a *Agent) Model() config.Resolved {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.model
}

// SetModel takes effect with the next message. The conversation carries
// over: the log has one form whichever channel a model uses.
func (a *Agent) SetModel(m config.Resolved) {
	a.cfg.Trace.Hide(m.Provider+" key", m.Secret)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.model = m
}

// ErrBusy is returned for a message sent while a run is going.
var ErrBusy = errors.New("agent: a run is already going in this session")

// Run sends one message. Cancelling ctx stops the run, which still ends with
// its Done.
func (a *Agent) Run(ctx context.Context, message string) (<-chan Msg, error) {
	a.mu.Lock()
	if a.busy {
		a.mu.Unlock()
		return nil, ErrBusy
	}
	a.busy = true
	a.runs++
	run := fmt.Sprintf("%d", a.runs)
	model := a.model
	a.current = &checkpoint{before: map[string]snapshot{}, after: map[string]snapshot{}}
	message = a.withUndone(message)
	a.mu.Unlock()
	// What an aborted run left unchecked is not this message's business.
	a.watch.Reset()
	a.streak.reset()
	a.idle.reset()

	// Buffered so a burst of small chunks does not hand each one over singly.
	out := make(chan Msg, 64)
	send := func(m Msg) {
		a.record(run, m)
		out <- m
	}
	go func() {
		defer close(out)
		a.cfg.Trace.Write(run, "run", map[string]any{"message": message, "model": model.ID, "provider": model.Provider, "channel": model.Channel, "mode": a.Mode(), "language": a.cfg.Language})
		m := &meter{Client: a.cfg.Trace.Client(model.Client), model: model.ID, send: send,
			spend: spending{next: a.cfg.AskTokens, max: a.cfg.MaxTokens}}
		loop := agentloop.New(a.loopConfig(ctx, model, m, send))
		res, err := loop.Run(ctx, agentloop.RunRequest{
			SessionID: a.cfg.SessionID,
			Message:   message,
			Context:   a.runContext(model.Model),
			OnEvent: func(e agentloop.RunEvent) {
				// The loop takes a refused call for a provider that failed.
				if e.Type == "error" && m.spend.halted() != nil {
					return
				}
				send(Event{e})
			},
		})
		if halt := m.spend.halted(); halt != nil && err != nil {
			err, res.Status = halt, "stopped"
			if errors.Is(halt, ErrMaxTokens) {
				res.Status = "max_tokens"
			}
		}
		a.seal()
		// Not busy before Done is out: a host sends the next message on it.
		a.mu.Lock()
		a.busy = false
		a.mu.Unlock()
		done := Done{Result: res, Err: err, Tokens: m.sum(), Unchecked: a.watch.Unchecked()}
		a.record(run, done)
		a.cfg.Trace.Sync()
		out <- done
	}()
	return out, nil
}

// runContext is what codeit adds to the core's prompt.
func (a *Agent) runContext(model config.Model) string {
	notes := ""
	if keepsNotes(model) && a.language == nil {
		notes = fmt.Sprintf(takesNotes, a.languageName())
	}
	working := workingOnCode
	if a.language != nil {
		working = workingOnPython
	}
	return notes + workspaceInfo(a.cfg.Root, time.Now()) + working + a.context
}

func (a *Agent) loopConfig(ctx context.Context, model config.Resolved, m *meter, send func(Msg)) agentloop.Config {
	who := &person{ctx: ctx, send: send, grants: a.cfg.Store, root: a.root}
	gate := sandbox.GateConfig{Grants: who}
	if a.cfg.Attended {
		gate.Approvals = who
	}
	profile := agentloop.ProfileFor(model.ContextWindow)
	cfg := agentloop.Config{
		LLM:      m,
		Model:    model.ID,
		Sessions: a.cfg.Store,
		Steps:    a.cfg.Store,
		SandboxBuilder: &agentloop.DefaultSandboxBuilder{
			Capabilities: a.capabilities(m, model, who),
			MaxLogBytes:  profile.MaxLogBytes,
			Gate:         func(agentloop.BuildContext) (sandbox.GateConfig, error) { return gate, nil },
		},
		Policy:       policy{mode: a.Mode, base: sandbox.DefaultPolicy{AllowCommands: a.cfg.AllowCommands}},
		ReplyAdapter: agentloop.NativeToolCalls,
		// A reply without a script describes work instead of doing it.
		RequireScript: true,
		MaxIterations: a.cfg.MaxSteps,
		RunTimeout:    runTimeout,
		Compactor:     &agentloop.SummarizingCompactor{LLM: m, Model: model.ID},
		// The loop is new for every message; a shared cache is what lets a
		// script that is run again find its earlier calls.
		CallCache: a.cache,
		AnswerCheck: func(context.Context, agentloop.AnswerCheckInput) (string, error) {
			return a.watch.Hint(), nil
		},
		CheckIn: func(_ context.Context, in agentloop.CheckInInput) string {
			a.askTokens(who, m)
			if hint := a.idle.next(in.Result, a.language != nil); hint != "" {
				a.streak.next() // it only looked, too
				return hint
			}
			if a.Mode() == ModePlan {
				return "" // nothing may be changed, and reading is the work
			}
			return a.streak.next()
		},
		ProseCheck: func(_ context.Context, in agentloop.AnswerCheckInput) (string, error) {
			if hint := a.watch.Hint(); hint != "" {
				return hint, nil
			}
			return ext.UnfinishedHint(in.Answer), nil
		},
	}
	if cfg.MaxIterations <= 0 {
		cfg.MaxIterations = DefaultMaxSteps
	}
	if a.language != nil {
		// The adapter rewrites a model's own tool markup into JavaScript, and
		// the loop refuses it beside another language.
		cfg.Language, cfg.ReplyAdapter = a.language, nil
	}
	if model.Channel == "tool" {
		cfg.Channel = agentloop.ChannelTool
	}
	profile.Apply(&cfg)
	return cfg
}

// wrote is told of a write that is about to happen.
func (a *Agent) wrote(ctx context.Context, rel string) {
	a.keep(rel)
	a.changes.note(a.root, rel)
	a.watch.Wrote(ctx, rel)
	a.streak.act()
}

func (a *Agent) capabilities(m *meter, model config.Resolved, who *person) []agentloop.Capability {
	pack := func(name, desc string, build func(agentloop.BuildContext) sandbox.Pack) agentloop.Capability {
		return agentloop.Capability{Name: name, Description: desc, Build: func(bc agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{a.idle.watch(build(bc))}, nil
		}}
	}
	caps := agentloop.DefaultCapabilities(m, model.ID)
	for i := range caps {
		build := caps[i].Build
		caps[i].Build = func(bc agentloop.BuildContext) ([]sandbox.Pack, error) {
			packs, err := build(bc)
			for j := range packs {
				packs[j] = a.idle.watch(packs[j])
			}
			return packs, err
		}
	}
	if a.cfg.Attended {
		caps = append(caps, pack("ask", "ask the user a question and wait for the answer", func(agentloop.BuildContext) sandbox.Pack {
			return sandbox.InputPack(who)
		}))
	}
	if keepsNotes(model.Model) && a.language == nil {
		caps = append(caps, pack("notes", "keep notes", func(agentloop.BuildContext) sandbox.Pack { return notesPack() }))
	}
	caps = append(caps,
		pack("workspace", "read and change files in the project directory", func(bc agentloop.BuildContext) sandbox.Pack {
			return ext.WorkspacePack(bc.Ctx, a.root, ext.WorkspaceOptions{RequireReadBeforeWrite: true, BeforeWrite: a.wrote})
		}),
		pack("exec", "run commands and read their output", func(bc agentloop.BuildContext) sandbox.Pack {
			// A real project's test suite takes longer than the pack's two minutes.
			return a.streak.watchExec(a.watch.WatchExec(ext.ExecPack(bc.Ctx, a.root, ext.ExecOptions{MaxTimeout: 10 * time.Minute})))
		}))
	return append(caps, skills.Capabilities(a.skills)...)
}

// record puts what the tape does not hold into the trace. Chunks are left
// out: the event that follows them carries the whole text.
func (a *Agent) record(run string, m Msg) {
	t := a.cfg.Trace
	switch m := m.(type) {
	case Event:
		if m.Type != "response_chunk" && m.Type != "script_chunk" {
			t.Write(run, "event", m.RunEvent)
		}
	case Usage:
		t.Write(run, "usage", m)
	case Approval:
		t.Write(run, "approval", map[string]any{"func": m.Func, "targets": m.Targets, "question": m.Question, "reason": m.Reason})
	case Question:
		t.Write(run, "question", m.InputRequestData)
	case Done:
		d := map[string]any{"status": m.Result.Status, "steps": m.Result.Steps, "tokens": m.Tokens}
		if m.Err != nil {
			d["error"] = m.Err.Error()
		}
		if len(m.Unchecked) > 0 {
			d["unchecked"] = m.Unchecked
		}
		t.Write(run, "done", d)
	}
}
