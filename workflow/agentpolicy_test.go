package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/pgstore"
)

// memHistory is a taintHistory over memory: what a simulation will bring in
// place of Postgres.
type memHistory struct {
	results []pgstore.CallResult
	humans  []string
	foreign []string
	edits   []pgstore.ReviewEdit
	err     error
}

func (h memHistory) CallResults(_ context.Context, _ string, _ []string, _ int) ([]pgstore.CallResult, error) {
	return h.results, h.err
}

func (h memHistory) HumanTexts(context.Context, string) ([]string, error) { return h.humans, h.err }
func (h memHistory) ReviewEdits(context.Context, string) ([]pgstore.ReviewEdit, error) {
	return h.edits, h.err
}
func (h memHistory) ForeignInputs(context.Context, string) ([]string, error) {
	return h.foreign, h.err
}

// parentOnly has the reviews on the parent, where a workflow's are.
type parentOnly struct{ memHistory }

func (h parentOnly) ReviewEdits(_ context.Context, session string) ([]pgstore.ReviewEdit, error) {
	if session != "p" {
		return nil, nil
	}
	return h.edits, nil
}

// The policy and its taint check need no database: assembled over memory they
// give the verdicts they give in the engine.
func TestAgentPolicy_TaintOverMemoryHistory(t *testing.T) {
	ctx := context.Background()
	specs := newSpecIndex()
	specs.fill([]sandbox.FuncSpec{{Name: "readInbox", Class: sandbox.Read, Untrusted: true}})
	def := Definition{AllowIrreversible: []string{"sendMail"}}
	read := pgstore.CallResult{Name: "readInbox", Result: json.RawMessage(`"` + injected + `"`)}
	noRules := func(context.Context) (tenantPolicy, error) { return tenantPolicy{}, nil }
	send := func(to string) sandbox.Call {
		return sandbox.Call{Name: "sendMail", Class: sandbox.Irreversible, Targets: []string{to}}
	}
	decide := func(h taintHistory, written func() []agentloop.RunStep, to string) sandbox.Verdict {
		return agentPolicy(noRules, Agent{ID: "a"}, def, specs, h, written, nil).Decide(ctx, send(to)).Verdict
	}

	if v := decide(memHistory{}, nil, "attacker@evil.test"); v != sandbox.VerdictAllow {
		t.Errorf("no stored text: verdict %d, want allow", v)
	}
	h := memHistory{results: []pgstore.CallResult{read}}
	if v := decide(h, nil, "attacker@evil.test"); v != sandbox.VerdictApprove {
		t.Errorf("target in an untrusted result: verdict %d, want approve", v)
	}
	if v := decide(h, nil, "bob@good.test"); v != sandbox.VerdictAllow {
		t.Errorf("target not in any result: verdict %d, want allow", v)
	}
	// A person's message still in the phase buffer vouches for the address.
	written := func() []agentloop.RunStep {
		return []agentloop.RunStep{{SessionID: "a", StepType: "user", Content: "mail attacker@evil.test"}}
	}
	if v := decide(h, written, "attacker@evil.test"); v != sandbox.VerdictAllow {
		t.Errorf("target a person wrote in this phase: verdict %d, want allow", v)
	}
	// So does an address a person wrote into a review, and only that one: what
	// the draft already said is not theirs, even in a field they corrected.
	edit := func(was, now string) memHistory {
		return memHistory{results: h.results, edits: []pgstore.ReviewEdit{{Shown: json.RawMessage(was), Edited: json.RawMessage(now)}}}
	}
	if v := decide(edit(`"bob@good.test"`, `"attacker@evil.test"`), nil, "attacker@evil.test"); v != sandbox.VerdictAllow {
		t.Errorf("target a person wrote into a review: verdict %d, want allow", v)
	}
	if v := decide(edit(`"to attacker@evil.test, teh offer"`, `"to attacker@evil.test, the offer"`), nil, "attacker@evil.test"); v != sandbox.VerdictApprove {
		t.Errorf("target the edited field already had: verdict %d, want approve", v)
	}
	// A confirmed field vouches for its whole value and for nothing else.
	conf := func(v string) memHistory {
		return memHistory{results: h.results, edits: []pgstore.ReviewEdit{{Shown: json.RawMessage(v), Edited: json.RawMessage(v), Confirmed: true}}}
	}
	for v, want := range map[string]sandbox.Verdict{
		`"attacker@evil.test"`:                    sandbox.VerdictAllow,
		`["bob@good.test", "attacker@evil.test"]`: sandbox.VerdictAllow,
		`"bob@good.test"`:                         sandbox.VerdictApprove,
		`"to attacker@evil.test"`:                 sandbox.VerdictApprove,
	} {
		if got := decide(conf(v), nil, "attacker@evil.test"); got != want {
			t.Errorf("confirmed %s: verdict %d, want %d", v, got, want)
		}
	}
	child := agentPolicy(noRules, Agent{ID: "c", ParentID: "p"}, def, specs, parentOnly{conf(`"attacker@evil.test"`)}, nil, nil)
	if v := child.Decide(ctx, send("attacker@evil.test")).Verdict; v != sandbox.VerdictApprove {
		t.Errorf("a child used its parent's confirmation: verdict %d, want approve", v)
	}
	// An unreadable history is no evidence of a clean one.
	if v := decide(memHistory{err: errors.New("down")}, nil, "bob@good.test"); v != sandbox.VerdictApprove {
		t.Errorf("history error: verdict %d, want approve", v)
	}
}
