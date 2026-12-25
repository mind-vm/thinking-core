package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
)

// A workflow script is a program run of the agent loop (ADR-0027): the host
// supplies the script, the model is never asked. This file is everything a
// script is given beyond the sandbox's own: the wrapper that frames it, the
// JavaScript library that is its vocabulary, and the two gated functions
// behind that vocabulary.

// wfPrefix and wfSuffix frame the author's code. The prefix is one line, so a
// position the sandbox reports in the wrapped script is one line too far down
// in the author's; scriptcheck reads positions in the same offset.
//
// __wfBegin resets what the library keeps between statements: a sandbox is
// reused, and a JavaScript variable set while installing a pack outlives the
// run that set it. __wfEnd turns the return value into the instance's output.
const (
	wfPrefix = "const input = __wfBegin(state.input); __wfEnd((function(){\n"
	wfSuffix = "\n})());"
)

func wrapWorkflow(code string) string { return wfPrefix + code + wfSuffix }

// wfBuiltins are the gated functions a workflow gets. workflowPolicy lets
// exactly these through unasked; matching on a "wf." prefix instead would let
// any host pack that picks such a name inherit the exemption.
var wfBuiltins = map[string]bool{"wf.stage": true, "wf.continueAsNew": true, "wf.spawn": true, "wf.wait": true, "wf.signal": true, "wf.correlate": true, wfReview: true}

// wfStaged are the builtins whose cache record waits for the phase's commit,
// because what they staged does too. wf.wait and wf.signal are not among them,
// on purpose: their results are read by the taint check through the call
// cache, and a record held back until the commit would not be there when a
// later call of the same phase asks whether its target came from a child or
// from a signal.
var wfStaged = map[string]bool{"wf.stage": true, "wf.continueAsNew": true, "wf.spawn": true, "wf.correlate": true}

// defaultMaxChildren is how many agents one run of a workflow may start. The
// children are real agents with budgets and jobs, and a script that loops on
// agent() would otherwise start them until the tenant's cap stopped it.
const defaultMaxChildren = 20

// wfApprove is the gated function behind approve(). It is not in wfBuiltins:
// those are allowed unasked and their cache records wait for the phase's
// commit, and approve is the opposite on both counts. It is asked every time,
// by the policy, and its yes must be in the cache the moment it is given.
const wfApprove = "wf.approve"

// An approval's role is a name a principal can hold, and it becomes part of
// the function an approver reads ("approve:finance"), so it is kept to
// characters that cannot make that line say something else.
var roleName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// signalNameRe is what a signal may be called, the shape scriptcheck enforces
// on the literal and the door of Engine.Signal on what a sender names.
var signalNameRe = roleName

const (
	// maxApproveDataBytes bounds what an approver is shown; it is stored
	// with the approval and in the step that holds the suspension.
	maxApproveDataBytes = 64 << 10
	// maxApproveTTL is the longest an approve() may wait. A wait with no end
	// is a workflow nobody can reason about; a year is longer than any
	// process that is meant to finish.
	maxApproveTTL = 365 * 24 * time.Hour
)

// workflowApprovalPayload is the suspension payload of an approval. It is the
// core's payload plus what only approve() knows: who the question is for and
// how long it may wait. Both are read back by openApproval, which stores them.
type workflowApprovalPayload struct {
	Func     string          `json:"func"`
	Class    string          `json:"class"`
	Question string          `json:"question"`
	Reason   string          `json:"reason"`
	Targets  []string        `json:"targets"`
	Args     json.RawMessage `json:"args,omitempty"`
	Role     string          `json:"role,omitempty"`
	TTLMs    int64           `json:"ttl_ms,omitempty"`
	// Review, Editable and Confirm are set by review(). Confirm names the
	// fields whose values a yes vouches for (confirmedByPerson).
	Review   bool     `json:"review,omitempty"`
	Editable []string `json:"editable,omitempty"`
	Confirm  []string `json:"confirm,omitempty"`
	waitPlan
}

// wfApprovals asks the way the core does, except for approve(): its question
// is addressed to a role and may carry its own deadline, and its function is
// named "approve:<role>" so that the feed, the approvals list and a scenario
// all read it as the question it is and not as the plumbing behind it.
type wfApprovals struct{ inner sandbox.Approvals }

func (a wfApprovals) RequestApproval(ctx context.Context, c sandbox.Call, question, reason string) (bool, error) {
	if c.Name != wfApprove {
		return a.inner.RequestApproval(ctx, c, question, reason)
	}
	role, data, ttl, err := approveArgs("approve", c)
	if err != nil {
		return false, err
	}
	p := workflowApprovalPayload{
		Func: "approve:" + role, Class: c.Class.String(), Question: question, Reason: reason,
		Targets: []string{}, Role: role, TTLMs: ttl.Milliseconds(),
	}
	if data != nil {
		p.Args = data
	}
	if p, err = withPlan("approve", c, 3, p); err != nil {
		return false, err
	}
	return false, sandbox.Suspend(sandbox.SuspendApproval, p)
}

// approveArgs reads and checks approve()'s arguments: the role, the data the
// approver is shown as JSON (nil when there is none), and the deadline (zero
// for the engine's default). fn is the word the script used.
func approveArgs(fn string, c sandbox.Call) (role string, data json.RawMessage, ttl time.Duration, err error) {
	role, _ = c.Arg(0).(string)
	if !roleName.MatchString(role) {
		return "", nil, 0, fmt.Errorf(fn+": the role must be a name of 1 to 64 letters, digits, '_', '.' or '-' (the role a principal holds), got %v", c.Arg(0))
	}
	if v := c.Arg(1); v != nil {
		b, merr := json.Marshal(v)
		if merr != nil {
			return "", nil, 0, fmt.Errorf(fn+": the data cannot be shown to an approver as JSON: %w", merr)
		}
		if len(b) > maxApproveDataBytes {
			return "", nil, 0, fmt.Errorf(fn+": the data is %d bytes, over the %d an approver is shown; pass what the decision needs, not everything", len(b), maxApproveDataBytes)
		}
		data = b
	}
	var ms float64
	switch n := c.Arg(2).(type) {
	case nil:
	case int64:
		ms = float64(n)
	case float64:
		ms = n
	default:
		return "", nil, 0, fmt.Errorf(fn+": ttl must be a number of milliseconds or a duration like ms(\"2d\"), got %v", c.Arg(2))
	}
	if c.Arg(2) != nil {
		if math.IsNaN(ms) || !(ms >= 1) || ms > float64(maxApproveTTL.Milliseconds()) {
			return "", nil, 0, fmt.Errorf(fn+": ttl must be between 1ms and 365 days, got %v", c.Arg(2))
		}
		ttl = time.Duration(ms) * time.Millisecond
	}
	return role, data, ttl, nil
}

// defaultWorkflowMaxCalls is the gated calls one workflow script may make. It
// is higher than an agent's: a script a person wrote is not looping on a
// model's whim, and a stage() is a call. continueAsNew is the way past it.
const defaultWorkflowMaxCalls = 500

// maxContinueBytes bounds the input a continueAsNew hands to the next run: it
// is stored as the run's first message and as state.
const maxContinueBytes = 256 << 10

// continuationBody is the user step of a continued run. It carries no data on
// purpose: the taint check reads every user step as text a person wrote, and
// the next input is whatever the script computed, which may be an address from
// a page. The data travels in state.input, which the wrapper reads, and which
// the check does not trust.
const continuationBody = "(continued)"

type stagedStage struct {
	Seq   int64
	Index int
	Name  string
}

type stagedContinue struct {
	Seq   int64
	Index int
	Input json.RawMessage
}

// stagedSpawn is a child agent the script asked for and the commit has not yet
// started. ID is derived from the call, so it is the same however often the
// call is staged.
type stagedSpawn struct {
	Seq          int64
	Index        int
	ID           string
	Name         string
	Version      int
	Input        json.RawMessage
	BudgetMicros *int64
	Stage        string
	Sources      []string
}

func (s *effectStage) addSpawn(it stagedSpawn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.spawns {
		if x.Seq == it.Seq && x.Index == it.Index {
			return
		}
	}
	s.spawns = append(s.spawns, it)
}

func (s *effectStage) stagedSpawns() []stagedSpawn {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]stagedSpawn(nil), s.spawns...)
}

func (s *effectStage) spawnCount(seq int64) int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, x := range s.spawns {
		if x.Seq == seq {
			n++
		}
	}
	return n
}

func (s *effectStage) addStage(it stagedStage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.stages {
		if x.Seq == it.Seq && x.Index == it.Index {
			return
		}
	}
	s.stages = append(s.stages, it)
}

func (s *effectStage) stagedStages() []stagedStage {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]stagedStage(nil), s.stages...)
}

// stagedCorrelate is a key the script asked the instance to be addressed by.
// The commit writes it with the phase's steps, so a key exists exactly when
// the suspension that makes it useful does.
type stagedCorrelate struct {
	Seq   int64
	Index int
	Key   string
}

func (s *effectStage) addCorrelate(it stagedCorrelate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.correlations {
		if x.Seq == it.Seq && x.Index == it.Index {
			return
		}
	}
	s.correlations = append(s.correlations, it)
}

func (s *effectStage) stagedCorrelations() []stagedCorrelate {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]stagedCorrelate(nil), s.correlations...)
}

func (s *effectStage) setContinue(it stagedContinue) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cont = &it
}

func (s *effectStage) stagedContinue() *stagedContinue {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cont == nil {
		return nil
	}
	c := *s.cont
	return &c
}

// workflowCapability is the capability every workflow definition gets, and no
// agent: a model that could call wf.stage would write events nobody planned.
func workflowCapability(st *effectStage, env wfEnv) agentloop.Capability {
	return agentloop.Capability{
		Name: "workflow", Description: "stage(), agent(), continueAsNew(), when(), ms(): the workflow vocabulary", AlwaysOn: true,
		Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{workflowPack(st, env)}, nil
		},
	}
}

// wfEnv is what the workflow's gated functions know about the instance they
// serve. It is closed over when the capability is built rather than threaded
// through BuildContext, so the pack stays free of any database.
type wfEnv struct {
	// agents are the agent definitions the workflow may start, by the name
	// the script uses, each at the version pinned when the workflow was
	// published.
	agents      map[string]int
	maxChildren int
	// children counts the agents already started by the script step seq of
	// the instance, which is what "one run" is: a run is one script, and a
	// resume re-runs the same step. Nil counts none.
	children func(ctx context.Context, parentID string, seq int64) (int, error)
	// open says whether an agent version may still be started: an error that
	// names why when it may not. Nil is open.
	open func(ctx context.Context, name string, version int) error
	// sources are the functions of this workflow's own sandbox that return
	// text a third party wrote. They are recorded with each child, which
	// cannot know them (its sandbox has other packs), so that what the
	// workflow read and handed on is still a source when the child sends.
	sources func() []string
	// signals are the names this version's code declared at publish. A script
	// that waits for another name (a stored version that predates the check)
	// is refused in front of the script. Nil checks the shape only, which is
	// what a simulation of a definition that was never published can do.
	signals []string
	// key is the correlation key the instance held when the phase loaded it
	// ("" when it has none). A key is not changed once set, so correlate()
	// compares against it without a query.
	key string
	// runVersion is the definition version the current run started with: what
	// version() returns. It is the agent row's run_version, which only the
	// commit that starts a run writes.
	runVersion int64
	// keyHolder returns the id of another live instance of this definition that
	// holds key, or "" when none does. Nil in a simulation, which has no other
	// instances to collide with.
	keyHolder func(ctx context.Context, key string) (string, error)
}

// childNamespace makes a child's id a function of the call that started it
// and nothing else (uuid v5), so a commit that is repeated names the same
// child instead of starting another.
var childNamespace = uuid.MustParse("6f1c1d1e-3b0a-5c7e-9a42-7d2f0c8b1a55")

func childID(parentID string, seq int64, index int) string {
	return uuid.NewSHA1(childNamespace, []byte(fmt.Sprintf("%s:%d:%d", parentID, seq, index))).String()
}

// waitPayload is the payload of the SuspendEvent a wf.wait raises: which
// children the instance waits for, and how. It is stored on the agent, and is
// all the engine needs to decide at commit time whether the wait is over.
type waitPayload struct {
	// Connection and Error are set for a call that failed with NeedsConnection.
	Connection string   `json:"connection,omitempty"`
	Error      string   `json:"error,omitempty"`
	Mode       string   `json:"mode"`
	Children   []string `json:"children,omitempty"`
	// Signal is the name a waitModeSignal wait takes; no child is listed.
	Signal string `json:"signal,omitempty"`
	Stage  string `json:"stage,omitempty"`
	// TimeoutMs, when set, schedules a WaitDeadlineArgs job at the commit that
	// leaves the instance waiting.
	TimeoutMs int64 `json:"timeout_ms,omitempty"`
}

func (p waitPayload) lists(id string) bool { return slices.Contains(p.Children, id) }

// waitModeAll resumes the script when every child has ended (agent() and all());
// waitModeRace when the first has (race()).
//
// waitModeCancel is not a wait for anything: it ends at once and kills the
// children it lists that have not ended. The lib uses it when an all() or
// race() fails after it has started some agents (a later thunk throws, or a
// thunk has the wrong shape), because the error is catchable, a script that
// catches it goes on, and agents nobody will read would otherwise keep
// running and spending until the instance ends.
const (
	waitModeAll    = "all"
	waitModeRace   = "race"
	waitModeCancel = "cancel"
	// waitModeSignal is signal(name): not a wait for agents at all, but it
	// suspends the same way (a SuspendEvent), so that the one place that
	// decides a wait under the instance's lock is also where a signal is taken.
	waitModeSignal = "signal"
)

// maxWaitTimeout is the longest a wait may be given. Like an approval's TTL, a
// wait with no practical end is a workflow nobody can reason about.
const maxWaitTimeout = 365 * 24 * time.Hour

// workflowPack binds wf.stage and wf.continueAsNew and installs the library
// that is the script's actual surface. Both functions are Write: they change
// only the instance's own record, which a rollback of the phase takes back.
//
// Their handlers stage into the phase's buffer instead of writing. The
// commit writes the buffer with the phase's steps, and the cache records of
// these two functions wait for the same commit (loopFor), so a phase that is
// dropped leaves neither an event nor a cache entry, and the retry stages
// again, while a phase that committed is replayed from the cache and stages
// nothing a second time.
func workflowPack(st *effectStage, env wfEnv) sandbox.Pack {
	return sandbox.Pack{
		Name:        "workflow",
		Description: "Workflow vocabulary",
		Prompt:      "", // a workflow's author reads the documentation, not a model
		Funcs: []sandbox.FuncSpec{
			spawnSpec(st, env),
			waitSpec(env),
			signalSpec(env),
			correlateSpec(st, env),
			{
				Name:  "wf.stage",
				Class: sandbox.Write,
				Validate: func(c sandbox.Call) error {
					name, ok := c.Arg(0).(string)
					if !ok || strings.TrimSpace(name) == "" || len(name) > 200 {
						return fmt.Errorf("stage: the name must be a non-empty string of at most 200 characters, got %v", c.Arg(0))
					}
					return nil
				},
				Handler: func(c sandbox.Call) (any, error) {
					if c.Session.Seq <= 0 {
						return nil, fmt.Errorf("stage: cannot be recorded from a step that was not saved; try again")
					}
					st.addStage(stagedStage{Seq: c.Session.Seq, Index: c.Index, Name: c.String(0)})
					return nil, nil
				},
				// Nothing real happens in a simulation, and the script gets
				// the same null: the simulator reads stages from the calls it
				// observes, not from a buffer.
				Simulate: func(sandbox.Call, *sandbox.SimState) (any, error) { return nil, nil },
			},
			{
				Name:  wfApprove,
				Class: sandbox.Write,
				Validate: func(c sandbox.Call) error {
					role, _, ttl, err := approveArgs("approve", c)
					if err == nil {
						_, err = planArg("approve", c.Arg(3), role, ttl)
					}
					return err
				},
				Ask: func(c sandbox.Call) string {
					role, data, _, _ := approveArgs("approve", c)
					q := "The workflow asks " + role + " to approve"
					if len(data) > 0 {
						q += ": " + truncate(string(data), 400)
					}
					return q
				},
				// The gate lets a call through only after a person said yes
				// (workflowPolicy asks every time), so reaching the handler
				// is the answer. A no never gets here: the gate throws, and
				// the library turns that into false. The core hands a
				// resolution of "granted" or "denied" to the gate and not to
				// Call.Resolved, so the handler could not read it anyway.
				Handler: func(sandbox.Call) (any, error) { return true, nil },
				// In a simulation the gate still asks, and the scenario answers
				// (answers.approvals["approve:<role>"]) at the suspension; only
				// the handler is simulated, and it has nothing to reach.
				Simulate: func(sandbox.Call, *sandbox.SimState) (any, error) { return true, nil },
			},
			reviewSpec(),
			{
				Name:  "wf.continueAsNew",
				Class: sandbox.Write,
				Validate: func(c sandbox.Call) error {
					_, err := continueInput(c)
					return err
				},
				Handler: func(c sandbox.Call) (any, error) {
					if c.Session.Seq <= 0 {
						return nil, fmt.Errorf("continueAsNew: cannot be recorded from a step that was not saved; try again")
					}
					in, err := continueInput(c)
					if err != nil {
						return nil, err
					}
					st.setContinue(stagedContinue{Seq: c.Session.Seq, Index: c.Index, Input: in})
					return nil, nil
				},
				Simulate: func(c sandbox.Call, _ *sandbox.SimState) (any, error) {
					_, err := continueInput(c)
					return nil, err
				},
			},
		},
		Install: func(s *sandbox.Sandbox) {
			// Named, so its functions' frames are not the author's: the core
			// reports call sites only from unnamed programs, and a call made
			// inside when() or all() would otherwise point into this library.
			rt := s.Runtime()
			// An exception to "every function a script can call is bound with
			// Sandbox.Func" (AGENTS.md), on purpose. Gated, when() would take
			// a call index, and the calls after it would be keyed differently
			// from every run recorded before: the call cache and the
			// replay of a suspended script are both keyed by (Seq, Index).
			// The log also needs the script's own frame, which only the
			// runtime can read. It is safe because these two functions reach
			// nothing: no file, network, clock or process, and no host
			// state. They write only this run's own branch list (cleared at
			// the start of each execution, capped), which is read back for
			// the simulation report and never reaches a prompt or a model.
			// CheckWorkflow refuses any author code that names a "__wf"
			// identifier, so a script cannot write the log itself.
			_ = rt.Set("__wfBranchBegin", func() { st.resetBranches() })
			_ = rt.Set("__wfBranch", func(label string, value bool) {
				if sites := s.GivenCallSites(); sites != nil {
					if len(sites) > 0 {
						st.addBranch(branchHit{line: sites[0].Line, col: sites[0].Col, label: label, value: value})
					}
					return
				}
				st.noteBranch(rt.CaptureCallStack(branchFrames, nil), label, value)
			})
			// version() is ungated for the same reason as the two above, and is
			// safe for the same reason: it reads one number, the version this
			// run started with, and nothing that can differ between a run and
			// its replay. Gated, it would take a call index and shift every
			// call after it. It is not the instance's current definition
			// version: that may move under a waiting instance, and a branch
			// written for "v3 and later" must take the same side every time
			// the run is replayed.
			runVersion := env.runVersion
			_ = rt.Set("version", func() int64 { return runVersion })
			if _, err := rt.RunScript("workflow:lib", workflowLibJS); err != nil {
				// A library that does not load is a bug of ours, found by the
				// first test that builds a workflow sandbox.
				panic("workflow: library does not load: " + err.Error())
			}
		},
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// spawnSpec is wf.spawn: it stages a child agent and returns its id. Nothing
// is started here. The child is inserted by the commit of this phase, in the
// same transaction as the suspension that follows, so a child exists exactly
// when the parent's record of having asked for it does.
func spawnSpec(st *effectStage, env wfEnv) sandbox.FuncSpec {
	spec := sandbox.FuncSpec{
		Name:  "wf.spawn",
		Class: sandbox.Write,
		Validate: func(c sandbox.Call) error {
			name, _, _, err := spawnArgs(c, env)
			if err != nil {
				return err
			}
			// Here and not only at the commit: a refusal there fails the
			// parent's commit on every attempt, until its job gives up and
			// fails the whole instance, where here the script can catch it.
			if env.open != nil {
				return env.open(c.Context(), name, env.agents[name])
			}
			return nil
		},
		Handler: func(c sandbox.Call) (any, error) {
			if c.Session.Seq <= 0 {
				return nil, fmt.Errorf("agent: cannot be recorded from a step that was not saved; try again")
			}
			name, in, budget, err := spawnArgs(c, env)
			if err != nil {
				return nil, err
			}
			// Per run, not per instance: continueAsNew is the way past the
			// call cap, and a cap that counted every run would take that
			// way away again.
			n := st.spawnCount(c.Session.Seq)
			if env.children != nil {
				stored, err := env.children(c.Context(), c.Session.ID, c.Session.Seq)
				if err != nil {
					return nil, fmt.Errorf("agent: cannot count the agents this run started: %w", err)
				}
				n += stored
			}
			if n >= env.maxChildren {
				return nil, fmt.Errorf("agent: this run has already started %d agents, the most one run may; do the rest after continueAsNew(), in a run of its own", n)
			}
			id := childID(c.Session.ID, c.Session.Seq, c.Index)
			stage, _ := c.Arg(3).(string)
			var sources []string
			if env.sources != nil {
				sources = env.sources()
			}
			st.addSpawn(stagedSpawn{Seq: c.Session.Seq, Index: c.Index, ID: id, Name: name, Version: env.agents[name], Input: in, BudgetMicros: budget, Stage: stage, Sources: sources})
			return id, nil
		},
	}
	// A simulation stages the spawn like the engine does and starts nothing:
	// the handler only writes the phase's in-memory buffer and reaches no
	// queue, database or model. The driver reads the buffer when the wait
	// suspends and answers each child from the scenario, so the id, the
	// sources and the input a child sees are the ones this handler computed.
	spec.Simulate = func(c sandbox.Call, _ *sandbox.SimState) (any, error) { return spec.Handler(c) }
	return spec
}

// spawnArgs reads agent(name, input, opts) as the lib passes it: name, input,
// opts (null or {budgetMicros}), stage.
func spawnArgs(c sandbox.Call, env wfEnv) (name string, input json.RawMessage, budget *int64, err error) {
	name, ok := c.Arg(0).(string)
	if _, known := env.agents[name]; !ok || !known {
		names := make([]string, 0, len(env.agents))
		for n := range env.agents {
			names = append(names, n)
		}
		sort.Strings(names)
		return "", nil, nil, fmt.Errorf("agent: %v is not an agent this workflow declares (it declares: %s)", c.Arg(0), strings.Join(names, ", "))
	}
	input, err = json.Marshal(c.Arg(1))
	if err != nil {
		return "", nil, nil, fmt.Errorf("agent(%s): the input cannot be sent as JSON: %w", name, err)
	}
	if len(input) > maxInputBytes {
		return "", nil, nil, fmt.Errorf("agent(%s): the input is %d bytes, over the %d an agent can start with; pass what it needs, not everything", name, len(input), maxInputBytes)
	}
	if msg, err := inputAsMessage(input); err != nil || msg == "" {
		return "", nil, nil, fmt.Errorf("agent(%s): an agent needs a first message, and an empty string is none", name)
	}
	switch o := c.Arg(2).(type) {
	case nil:
	case map[string]any:
		for k, v := range o {
			if k != "budgetMicros" {
				return "", nil, nil, fmt.Errorf("agent(%s): unknown option %q; the only one is budgetMicros", name, k)
			}
			f, ok := v.(float64)
			if n, whole := v.(int64); whole { // what goja makes of 5000
				f, ok = float64(n), true
			}
			if !ok || f < 0 || f != math.Trunc(f) || f > math.MaxInt64/2 {
				return "", nil, nil, fmt.Errorf("agent(%s): budgetMicros must be a whole number of micro-dollars, 0 or more, got %v", name, v)
			}
			b := int64(f)
			budget = &b
		}
	default:
		return "", nil, nil, fmt.Errorf("agent(%s): the third argument is an options object like {budgetMicros: 50000}, got %v", name, c.Arg(2))
	}
	return name, input, budget, nil
}

// waitSpec is wf.wait. Its handler is pure: it suspends unless it was resumed
// with a delivery. Whether the wait is already over is decided at commit, under
// the parent's row lock, where it cannot race a child that ends.
//
// Untrusted, because what it returns is what other agents wrote, and an agent
// reads the open web. The taint check then treats an address that appears only
// in a child's answer the way it treats one that only a page contained.
func waitSpec(env wfEnv) sandbox.FuncSpec {
	spec := sandbox.FuncSpec{
		Name:      "wf.wait",
		Class:     sandbox.Write,
		Untrusted: true,
		Validate: func(c sandbox.Call) error {
			_, err := waitArgs(c, env)
			return err
		},
		Handler: func(c sandbox.Call) (any, error) {
			p, err := waitArgs(c, env)
			if err != nil {
				return nil, err
			}
			if r, ok := c.Resolved(); ok && r.Kind == "delivered" {
				var v any
				if err := json.Unmarshal(r.Value, &v); err != nil {
					return nil, fmt.Errorf("agent: what the engine delivered cannot be read: %w", err)
				}
				return v, nil
			}
			return nil, sandbox.Suspend(sandbox.SuspendEvent, p)
		},
	}
	// The handler is pure (it suspends or returns what was delivered), so a
	// simulation runs it: the suspension is what the driver answers, by
	// stubbing or running the children, and the delivery comes back through
	// the same Resolved path as in the engine.
	spec.Simulate = func(c sandbox.Call, _ *sandbox.SimState) (any, error) { return spec.Handler(c) }
	return spec
}

func waitArgs(c sandbox.Call, env wfEnv) (waitPayload, error) {
	mode, _ := c.Arg(0).(string)
	if mode != waitModeAll && mode != waitModeRace && mode != waitModeCancel {
		return waitPayload{}, fmt.Errorf("wait: mode must be %q, %q or %q, got %v", waitModeAll, waitModeRace, waitModeCancel, c.Arg(0))
	}
	raw, ok := c.Arg(1).([]any)
	if !ok || len(raw) == 0 || len(raw) > env.maxChildren {
		return waitPayload{}, fmt.Errorf("wait: expects the ids agent() started, between 1 and %d of them", env.maxChildren)
	}
	p := waitPayload{Mode: mode, Children: make([]string, len(raw))}
	for i, r := range raw {
		id, ok := r.(string)
		if !ok || !uuidRe.MatchString(id) {
			return waitPayload{}, fmt.Errorf("wait: %v is not an agent id", r)
		}
		p.Children[i] = id
	}
	p.Stage, _ = c.Arg(2).(string)
	if c.Arg(3) != nil {
		ms, err := timeoutArg("wait", c.Arg(3))
		if err != nil {
			return waitPayload{}, err
		}
		p.TimeoutMs = ms
	}
	return p, nil
}

// timeoutArg reads a timeout the way every wait takes it: a number of
// milliseconds, 1 ms to a year. In float64, and before any conversion: a
// Duration of 1e13 milliseconds wraps negative (a deadline in the past that
// ends the wait at once) and Infinity converts however the platform likes.
func timeoutArg(fn string, v any) (int64, error) {
	var ms float64
	switch n := v.(type) {
	case int64:
		ms = float64(n)
	case float64:
		ms = n
	default:
		return 0, fmt.Errorf("%s: timeout must be a number of milliseconds or a duration like ms(\"1h\"), got %v", fn, v)
	}
	if math.IsNaN(ms) || !(ms >= 1) || ms > float64(maxWaitTimeout.Milliseconds()) {
		return 0, fmt.Errorf("%s: timeout must be between 1ms and 365 days, got %v", fn, v)
	}
	return int64(ms), nil
}

// signalSpec is wf.signal(name, timeout). Like wf.wait its handler is pure: it
// suspends unless it was resumed with a delivery, and whether a signal is
// already there is decided at commit, under the instance's row lock, where it
// cannot race a sender. A delivery is {payload, timedOut}.
//
// Untrusted: the payload is whatever an outside system sent, which is the
// reason the check for a send to an address found only in it asks first.
func signalSpec(env wfEnv) sandbox.FuncSpec {
	spec := sandbox.FuncSpec{
		Name:      "wf.signal",
		Class:     sandbox.Write,
		Untrusted: true,
		Validate: func(c sandbox.Call) error {
			_, err := signalArgs(c, env)
			return err
		},
		Handler: func(c sandbox.Call) (any, error) {
			p, err := signalArgs(c, env)
			if err != nil {
				return nil, err
			}
			if r, ok := c.Resolved(); ok && r.Kind == "delivered" {
				var v any
				if err := json.Unmarshal(r.Value, &v); err != nil {
					return nil, fmt.Errorf("signal: what the engine delivered cannot be read: %w", err)
				}
				return v, nil
			}
			return nil, sandbox.Suspend(sandbox.SuspendEvent, p)
		},
	}
	// Pure, like wf.wait's: the suspension is what a driver answers, and the
	// delivery comes back through the same Resolved path as in the engine.
	spec.Simulate = func(c sandbox.Call, _ *sandbox.SimState) (any, error) { return spec.Handler(c) }
	return spec
}

func signalArgs(c sandbox.Call, env wfEnv) (waitPayload, error) {
	name, _ := c.Arg(0).(string)
	if !signalNameRe.MatchString(name) {
		return waitPayload{}, fmt.Errorf("signal: the name must be 1 to 64 letters, digits, '_', '.' or '-', got %v", c.Arg(0))
	}
	if env.signals != nil && !slices.Contains(env.signals, name) {
		return waitPayload{}, fmt.Errorf("signal: %q is not a signal this version declares (it declares: %s)", name, strings.Join(env.signals, ", "))
	}
	p := waitPayload{Mode: waitModeSignal, Signal: name}
	if c.Arg(1) != nil {
		ms, err := timeoutArg("signal", c.Arg(1))
		if err != nil {
			return waitPayload{}, err
		}
		p.TimeoutMs = ms
	}
	return p, nil
}

// correlateKey is the key a script gave correlate(): a string a sender can put
// in a URL and a log line can carry.
func correlateKey(c sandbox.Call) (string, error) {
	key, ok := c.Arg(0).(string)
	if !ok {
		return "", fmt.Errorf("correlate: the key must be a string (use String(id) for a number), got %v", c.Arg(0))
	}
	if err := checkKeyShape(key); err != nil {
		return "", fmt.Errorf("correlate: %v", err)
	}
	return key, nil
}

// correlateSpec is wf.correlate(key): it gives the running instance the business
// key an outside system addresses it by (a signal sent to definition and key).
//
// Validate does the refusals, so that a script can catch them: another live
// instance of the definition that holds the key (a second invoice with the
// same number is a business error the script can answer, not a crash), and a
// different key than the one the instance already has. A key is not changed
// once set because a sender that was told "invoice 4711" must not find the
// instance gone from it; the same key again is a no-op, which a re-run of the
// script after a wait relies on. Between Validate and the commit another
// instance may still take the key; the unique index then fails the commit, the
// phase is retried, and Validate refuses.
func correlateSpec(st *effectStage, env wfEnv) sandbox.FuncSpec {
	return sandbox.FuncSpec{
		Name:  "wf.correlate",
		Class: sandbox.Write,
		Validate: func(c sandbox.Call) error {
			key, err := correlateKey(c)
			if err != nil {
				return err
			}
			if env.key != "" && env.key != key {
				return fmt.Errorf("correlate: this instance already has the key %q, and a key is not changed once set; it was asked for %q", env.key, key)
			}
			if env.keyHolder != nil {
				holder, err := env.keyHolder(c.Context(), key)
				if err != nil {
					return fmt.Errorf("correlate: could not check whether the key %q is free: %w", key, err)
				}
				if holder != "" {
					return fmt.Errorf("correlate: another live instance of this workflow (%s) already has the key %q; it is free again when that instance ends", holder, key)
				}
			}
			return nil
		},
		Handler: func(c sandbox.Call) (any, error) {
			if c.Session.Seq <= 0 {
				return nil, fmt.Errorf("correlate: cannot be recorded from a step that was not saved; try again")
			}
			key, err := correlateKey(c)
			if err != nil {
				return nil, err
			}
			// Two calls of one run asking for different keys: the first is
			// still only staged, so env.key cannot tell.
			for _, x := range st.stagedCorrelations() {
				if x.Key != key {
					return nil, fmt.Errorf("correlate: this run already asked for the key %q, and a key is not changed once set; it was asked for %q", x.Key, key)
				}
			}
			st.addCorrelate(stagedCorrelate{Seq: c.Session.Seq, Index: c.Index, Key: key})
			return nil, nil
		},
		// The simulated instance is alone, so no key collides; the script gets
		// the same null, and the format is still checked.
		Simulate: func(c sandbox.Call, _ *sandbox.SimState) (any, error) {
			_, err := correlateKey(c)
			return nil, err
		},
	}
}

// continueInput is the next run's input as canonical JSON.
func continueInput(c sandbox.Call) (json.RawMessage, error) {
	b, err := json.Marshal(c.Arg(0))
	if err != nil {
		return nil, fmt.Errorf("continueAsNew: the input cannot be sent as JSON: %w", err)
	}
	if len(b) > maxContinueBytes {
		return nil, fmt.Errorf("continueAsNew: the input is %d bytes, over the %d the next run can start with; pass what it needs, not everything", len(b), maxContinueBytes)
	}
	return b, nil
}

// workflowLibJS is the script's vocabulary. when and ms are plain JavaScript
// because they reach nothing: they exist so that a diagram can be drawn from
// the code (when names a branch) and so that a duration reads as one.
//
// agent() is a spawn and a wait in one call, and throws when the child did not
// end well: a script that wants to carry on catches it, like any error. The
// message names the child's own failure, which is text the child wrote.
const workflowLibJS = `
(function () {
  var g = globalThis;
  var current = null;
  var collecting = null;
  var units = { ms: 1, s: 1000, m: 60000, h: 3600000, d: 86400000 };
  var maxTimeout = 365 * 86400000;

  g.__wfBegin = function (input) {
    __wfBranchBegin();
    current = null;
    collecting = null;
    return input === undefined ? null : input;
  };
  g.__wfEnd = function (value) {
    answer(JSON.stringify(value === undefined ? null : value));
  };
  g.__wfStage = function () { return current; };

  g.stage = function (name) {
    wf.stage(name);
    current = name;
    return null;
  };
  g.when = function (label, condition) {
    if (typeof label !== 'string' || label === '') {
      throw new Error('when: the first argument is a label for the branch, a non-empty string');
    }
    __wfBranch(label, !!condition);
    return condition;
  };
  g.ms = function (duration) {
    if (typeof duration === 'number') return duration;
    var m = /^\s*(\d+(?:\.\d+)?)\s*(ms|s|m|h|d)\s*$/.exec(String(duration));
    if (!m) throw new Error('ms: expected a duration like "30d", "12h", "15m", "10s" or "500ms", got ' + JSON.stringify(duration));
    return Math.round(parseFloat(m[1]) * units[m[2]]);
  };
  // correlate(key) is how an outside system finds this instance later: it
  // sends a signal to the definition and the key. The key is data (an invoice
  // number), so it may be any string expression.
  g.correlate = function (key) {
    wf.correlate(key);
    return null;
  };
  g.continueAsNew = function (input) {
    wf.continueAsNew(input === undefined ? null : input);
    return null;
  };

  // A refusal reaches the script as the gate's own error, whose text starts
  // with the function's name and says the user declined (an expiry is a
  // refusal with a reason). Anything else is a mistake of the script, or the
  // engine's, and stays an error: a typo in a role must not read as "no".
  var declined = 'wf.approve: the user declined this';

  // waitPlan is what the options say about a question nobody answers, with the
  // durations in milliseconds, or null when they say nothing.
  function waitPlan(opts) {
    if (!opts || (opts.remind == null && opts.then == null && opts.postpone == null)) return null;
    var plan = {};
    if (opts.remind != null) plan.remind = g.ms(opts.remind);
    if (opts.postpone != null) plan.postpone = g.ms(opts.postpone);
    if (opts.then != null) {
      plan.then = (Array.isArray(opts.then) ? opts.then : [opts.then]).map(function (s) {
        if (!s || typeof s !== 'object') return s;
        s = Object.assign({}, s);
        if (s.ttl != null) s.ttl = g.ms(s.ttl);
        if (s.remind != null) s.remind = g.ms(s.remind);
        return s;
      });
    }
    return plan;
  }
  g.approve = function (role, data, opts) {
    if (opts !== undefined && opts !== null && (typeof opts !== 'object' || Array.isArray(opts))) {
      throw new Error('approve: the third argument is an options object like {ttl: ms("2d")}');
    }
    var ttl = opts && opts.ttl !== undefined ? g.ms(opts.ttl) : null;
    try {
      // The plan is passed only when there is one: a question asked before
      // there were plans has to match its record.
      var plan = waitPlan(opts);
      return plan ? wf.approve(role, data === undefined ? null : data, ttl, plan) : wf.approve(role, data === undefined ? null : data, ttl);
    } catch (e) {
      if (e && typeof e.message === 'string' && e.message.indexOf(declined) === 0) return false;
      throw e;
    }
  };

  // review(role, data, {edit, confirm, ttl, ...}) asks like approve() and lets
  // the person change the named fields; a yes vouches for the confirmed ones.
  // The answer is an object, for a no as well.
  g.review = function (role, data, opts) {
    if (opts !== undefined && opts !== null) {
      if (typeof opts !== 'object' || Array.isArray(opts) || Object.keys(opts).some(function (k) { return ['edit', 'confirm', 'ttl', 'remind', 'then', 'postpone'].indexOf(k) < 0; })) {
        throw new Error('review: the third argument is an options object like {edit: ["subject", "body"], ttl: ms("2d")}');
      }
    }
    var ttl = opts && opts.ttl !== undefined && opts.ttl !== null ? g.ms(opts.ttl) : null;
    var edit = opts && opts.edit ? opts.edit : [], confirm = opts && opts.confirm ? opts.confirm : [], plan = waitPlan(opts);
    return plan ? wf.review(role, data, ttl, edit, confirm, plan) : wf.review(role, data, ttl, edit, confirm);
  };

  // Inside an all/race thunk agent() only starts the child and returns a
  // handle; the one wait over all the handles comes after the last thunk.
  // collecting is the handles of the thunk list being run, null outside one.
  function Pending(id, name) { this.id = id; this.name = name; }

  function WorkflowTimeout(message) {
    var e = new Error(message);
    e.name = 'WorkflowTimeout';
    return e;
  }
  g.WorkflowTimeout = WorkflowTimeout;

  function failure(name, r) {
    return new Error('agent(' + JSON.stringify(name) + ') ' + (r.status === 'killed' ? 'was killed' : 'failed') + (r.error ? ': ' + r.error : ''));
  }

  // signal(name, {timeout}) waits for a message an outside system sends to
  // this instance and returns its payload, or null when the timeout passed
  // first. The null is a value and not a throw because "nobody answered" is
  // an ordinary outcome of a process, not a failure of the script.
  g.signal = function (name, opts) {
    if (opts !== undefined && opts !== null) {
      if (typeof opts !== 'object' || Array.isArray(opts) || Object.keys(opts).some(function (k) { return k !== 'timeout'; })) {
        throw new Error('signal: the second argument is an options object like {timeout: ms("30d")}');
      }
    }
    var timeout = null;
    if (opts && opts.timeout !== undefined && opts.timeout !== null) {
      timeout = g.ms(opts.timeout);
      if (typeof timeout !== 'number' || !isFinite(timeout) || timeout < 1 || timeout > maxTimeout) {
        throw new Error('signal: timeout must be between 1ms and 365 days, got ' + String(opts.timeout));
      }
    }
    var v = wf.signal(name, timeout);
    return v.timedOut ? null : v.payload;
  };

  g.agent = function (name, input, opts) {
    var id = wf.spawn(name, input === undefined ? null : input, opts === undefined ? null : opts, current);
    if (collecting !== null) {
      var h = new Pending(id, name);
      collecting.push(h);
      return h;
    }
    var r = wf.wait('all', [id], current).results[0];
    if (!r.ok) throw failure(name, r);
    return r.value;
  };

  // all() and race() run each thunk once, in order, with agent() collecting
  // instead of waiting, then wait once over every child. A branch is
  // () => agent(name, input): it must start exactly one agent and return that
  // handle. A branch that starts none (approve) has already run by the time
  // the wait begins, and in all() its value is kept in its place. Anything
  // else (two agents, a handle passed on as input, a member read off the
  // handle) would wait on the wrong set of children or on none, so it is an
  // error even for a stored version that CheckWorkflow never saw.
  //
  // all(): resumes when every child has ended, so one slow branch holds back
  // the others' failures; it then throws for the first failed branch in the
  // order listed (not the first to fail in time, which a rerun cannot agree
  // on). race(): resumes at the first child to end, kills the others, returns
  // {index, value}, and throws if that first one did not end well.
  // {timeout} (ms, or ms("1h")) kills the children still running when it
  // passes and throws WorkflowTimeout, which a script can catch.
  //
  // Whatever is checkable is checked before the first thunk runs, so a bad
  // call starts nothing. If a thunk or a spawn still throws after earlier
  // ones started agents, those are cancelled before the error goes on (a
  // 'cancel' wait, which kills them in the commit that ends it): the error is
  // catchable, and a script that catches it must not be left paying for
  // agents nobody reads.
  function parallel(kind, thunks, opts) {
    var shape = kind + '([() => agent(name, input), ...], {timeout})';
    if (!Array.isArray(thunks) || thunks.some(function (t) { return typeof t !== 'function'; })) {
      throw new Error(kind + ': the first argument is an array of functions, as ' + shape);
    }
    if (opts !== undefined && opts !== null) {
      if (typeof opts !== 'object' || Array.isArray(opts) || Object.keys(opts).some(function (k) { return k !== 'timeout'; })) {
        throw new Error(kind + ': the second argument is an options object like {timeout: ms("1h")}');
      }
    }
    var timeout = null;
    if (opts && opts.timeout !== undefined && opts.timeout !== null) {
      timeout = g.ms(opts.timeout);
      if (typeof timeout !== 'number' || !isFinite(timeout) || timeout < 1 || timeout > maxTimeout) {
        throw new Error(kind + ': timeout must be between 1ms and 365 days, got ' + String(opts.timeout));
      }
    }
    if (thunks.length === 0) {
      if (kind === 'race') throw new Error('race: needs at least one branch');
      return [];
    }
    var handles = [];
    var values = [];
    var outer = collecting;
    collecting = handles;
    try {
      for (var i = 0; i < thunks.length; i++) {
        var before = handles.length;
        var v = thunks[i]();
        var added = handles.length - before;
        if (added === 0 && kind === 'all') { values.push(v); continue; }
        if (added !== 1 || v !== handles[before]) {
          throw new Error(kind + ': branch ' + i + ' must start exactly one agent and return it, as () => agent(name, input); ' +
            'started ' + added + ' and returned ' + (v instanceof Pending ? 'a handle' : 'something else') + '. Put anything else before the ' + kind + '() call');
        }
        values.push(v);
      }
    } catch (e) {
      collecting = outer;
      if (handles.length > 0) {
        wf.wait('cancel', handles.map(function (h) { return h.id; }), current);
      }
      throw e;
    } finally {
      collecting = outer;
    }
    if (handles.length === 0) return values;
    var ids = handles.map(function (p) { return p.id; });
    var v = wf.wait(kind, ids, current, timeout);
    if (v.timedOut) {
      throw WorkflowTimeout(kind + '() timed out after ' + timeout + 'ms; the agents still running were killed');
    }
    if (kind === 'race') {
      var w = v.results[v.winner];
      if (!w.ok) throw failure(handles[v.winner].name, w);
      return { index: v.winner, value: w.value };
    }
    var out = [];
    var k = 0;
    for (var j = 0; j < values.length; j++) {
      if (!(values[j] instanceof Pending)) { out.push(values[j]); continue; }
      var r = v.results[k];
      if (!r.ok) throw failure(values[j].name, r);
      out.push(r.value);
      k++;
    }
    return out;
  }
  g.all = function (thunks, opts) { return parallel('all', thunks, opts); };
  g.race = function (thunks, opts) { return parallel('race', thunks, opts); };
})();
`

// workflowPolicy is the policy of a workflow instance: the agent's policy,
// with four differences. The first is that approve() is always a question
// to a person, whatever the definition's rules say.
//
//   - wf.stage and wf.continueAsNew are allowed whatever the definition's
//     rules say. They are the instance's own bookkeeping; asking a person
//     before each stage would make a workflow unusable.
//   - A function that judges (a Compute that declares a simulation stance, as
//     ai does) is denied. Judgment belongs in an agent, where it is gated,
//     budgeted and replayable; a workflow's script is read by people and its
//     branches are its author's.
//   - An External or Irreversible function that is not an Effect is denied.
//     The script runs again from the top after every wait, so a send made in
//     it directly would be made again; an Effect is delivered once, after the
//     commit, and an agent (in the engine versions that have them) is the
//     other route to the world.
func workflowPolicy(inner sandbox.Policy, effects map[string]Effect, specs *specIndex) sandbox.Policy {
	return sandbox.PolicyFunc(func(ctx context.Context, c sandbox.Call) sandbox.Decision {
		if wfBuiltins[c.Name] {
			return sandbox.Allow()
		}
		if c.Name == wfApprove {
			// Whatever the definition's rules say, and before the class
			// checks: approve() exists to ask a person, so a policy that would
			// let a Write through must not let this one through unasked.
			return sandbox.Approve("approve() asks the role it names; nobody can be asked in this run.")
		}
		switch c.Class {
		case sandbox.Compute:
			if specs != nil && specs.declaresStance(c.Name) {
				return sandbox.Deny(c.Name + " is a judgment, and a workflow's branches are its author's: put the judgment in an agent and call it with agent().")
			}
		case sandbox.External, sandbox.Irreversible:
			if _, ok := effects[c.Name]; !ok {
				return sandbox.Deny(c.Name + " reaches the world directly, and a workflow's script runs again from the top after every wait, so it would reach it again. Register it as an Effect, or let an agent do it.")
			}
		}
		return inner.Decide(ctx, c)
	})
}
