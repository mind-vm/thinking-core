package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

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

  ['agent', 'approve', 'all', 'race'].forEach(function (name) {
    g[name] = function () {
      throw new Error(name + '() is not available in this version of the engine: child agents and approvals are not implemented yet, so this workflow cannot run');
    };
  });
})();
`

// workflowPolicy is the policy of a workflow instance: the agent's policy,
// with three differences.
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
