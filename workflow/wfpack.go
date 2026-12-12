package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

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
var wfBuiltins = map[string]bool{"wf.stage": true, "wf.continueAsNew": true}

// wfApprove is the gated function behind approve(). It is not in wfBuiltins:
// those are allowed unasked and their cache records wait for the phase's
// commit, and approve is the opposite on both counts. It is asked every time,
// by the policy, and its yes must be in the cache the moment it is given.
const wfApprove = "wf.approve"

// An approval's role is a name a principal can hold, and it becomes part of
// the function an approver reads ("approve:finance"), so it is kept to
// characters that cannot make that line say something else.
var roleName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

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
	role, data, ttl, err := approveArgs(c)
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
	return false, sandbox.Suspend(sandbox.SuspendApproval, p)
}

// approveArgs reads and checks approve()'s arguments: the role, the data the
// approver is shown as JSON (nil when there is none), and the deadline (zero
// for the engine's default).
func approveArgs(c sandbox.Call) (role string, data json.RawMessage, ttl time.Duration, err error) {
	role, _ = c.Arg(0).(string)
	if !roleName.MatchString(role) {
		return "", nil, 0, fmt.Errorf("approve: the role must be a name of 1 to 64 letters, digits, '_', '.' or '-' (the role a principal holds), got %v", c.Arg(0))
	}
	if v := c.Arg(1); v != nil {
		b, merr := json.Marshal(v)
		if merr != nil {
			return "", nil, 0, fmt.Errorf("approve: the data cannot be shown to an approver as JSON: %w", merr)
		}
		if len(b) > maxApproveDataBytes {
			return "", nil, 0, fmt.Errorf("approve: the data is %d bytes, over the %d an approver is shown; pass what the decision needs, not everything", len(b), maxApproveDataBytes)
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
		return "", nil, 0, fmt.Errorf("approve: ttl must be a number of milliseconds or a duration like ms(\"2d\"), got %v", c.Arg(2))
	}
	if c.Arg(2) != nil {
		if !(ms >= 1) || time.Duration(ms)*time.Millisecond > maxApproveTTL {
			return "", nil, 0, fmt.Errorf("approve: ttl must be between 1ms and 365 days, got %v", c.Arg(2))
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
func workflowCapability(st *effectStage) agentloop.Capability {
	return agentloop.Capability{
		Name: "workflow", Description: "stage(), continueAsNew(), when(), ms(): the workflow vocabulary", AlwaysOn: true,
		Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{workflowPack(st)}, nil
		},
	}
}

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
func workflowPack(st *effectStage) sandbox.Pack {
	return sandbox.Pack{
		Name:        "workflow",
		Description: "Workflow vocabulary",
		Prompt:      "", // a workflow's author reads the documentation, not a model
		Funcs: []sandbox.FuncSpec{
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
					_, _, _, err := approveArgs(c)
					return err
				},
				Ask: func(c sandbox.Call) string {
					role, data, _, _ := approveArgs(c)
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
				// A scenario answers an approval by function and role
				// (answers.approvals["approve:finance"]); until workflow
				// simulation exists nothing may answer for the person, and a
				// default yes would be the script approving itself.
				NoSimulation: "approve() is a person's decision, which a simulation can only take from the scenario's answers.approvals; workflow simulation is not built yet, so it is refused",
			},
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
			if _, err := s.Runtime().RunString(workflowLibJS); err != nil {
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
// agent, approve, all and race are named here so that a workflow which calls
// one fails at once with a message that says why, instead of with
// "agent is not defined", which reads like a typo. They are implemented in
// the engine versions that run child agents.
const workflowLibJS = `
(function () {
  var g = globalThis;
  var current = null;
  var units = { ms: 1, s: 1000, m: 60000, h: 3600000, d: 86400000 };

  g.__wfBegin = function (input) {
    current = null;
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
    return condition;
  };
  g.ms = function (duration) {
    if (typeof duration === 'number') return duration;
    var m = /^\s*(\d+(?:\.\d+)?)\s*(ms|s|m|h|d)\s*$/.exec(String(duration));
    if (!m) throw new Error('ms: expected a duration like "30d", "12h", "15m", "10s" or "500ms", got ' + JSON.stringify(duration));
    return Math.round(parseFloat(m[1]) * units[m[2]]);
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
  g.approve = function (role, data, opts) {
    if (opts !== undefined && opts !== null && (typeof opts !== 'object' || Array.isArray(opts))) {
      throw new Error('approve: the third argument is an options object like {ttl: ms("2d")}');
    }
    var ttl = opts && opts.ttl !== undefined ? g.ms(opts.ttl) : null;
    try {
      return wf.approve(role, data === undefined ? null : data, ttl);
    } catch (e) {
      if (e && typeof e.message === 'string' && e.message.indexOf(declined) === 0) return false;
      throw e;
    }
  };

  ['agent', 'all', 'race'].forEach(function (name) {
    g[name] = function () {
      throw new Error(name + '() is not available in this version of the engine: child agents are not implemented yet, so this workflow cannot run');
    };
  });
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
