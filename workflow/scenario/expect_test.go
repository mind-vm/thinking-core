package scenario

import (
	"encoding/json"
	"strings"
	"testing"
)

func raw(ss ...string) []json.RawMessage {
	out := make([]json.RawMessage, len(ss))
	for i, s := range ss {
		out[i] = json.RawMessage(s)
	}
	return out
}

func sp(s string) *string { return &s }
func ip(i int) *int       { return &i }

// base is a run that touched every list the checks read.
func base() *Result {
	return &Result{
		Status: StatusCompleted,
		Answer: `{"id":"R-1","amount":12500}`,
		Calls: []CallEntry{
			{Seq: 1, Name: "crm.lookup", Class: "read", Args: raw(`"4711"`), Verdict: "allow"},
			{Seq: 2, Name: "createInvoice", Class: "write", Args: raw(`"K-7"`, `12500`), Verdict: "allow", Targets: []string{"invoices"}},
			{Seq: 3, Name: "deleteInvoice", Class: "write", Verdict: "deny"},
		},
		Approvals: []ApprovalEntry{
			{Call: "createInvoice", Seq: 2, Question: "ok?", Reason: "amount above limit", Roles: []string{"finance", "ops"}, Answer: "approve"},
		},
		Effects: []EffectEntry{
			{Name: "sendEmail", Class: "irreversible", Args: raw(`{"to":"a@b.c","subject":"Rechnung","body":"R-1"}`), Targets: []string{"a@b.c"}},
			{Name: "sendEmail", Class: "irreversible", Args: raw(`{"to":"x@y.z"}`), Targets: []string{"x@y.z"}},
		},
	}
}

func TestEvaluate(t *testing.T) {
	cases := []struct {
		name   string
		expect *Expect
		mutate func(*Result)
		pass   bool
		check  string // a check name that must be present
		detail string // substring of that check's detail
	}{
		{name: "nil expect passes without gaps", pass: true, check: "gaps"},
		{name: "nil expect fails on gaps", mutate: func(r *Result) { r.Gaps = []Gap{{Name: "exec"}} }, pass: false, check: "gaps", detail: "[exec] had no answer"},
		{name: "allow_gaps", expect: &Expect{AllowGaps: true}, mutate: func(r *Result) { r.Gaps = []Gap{{Name: "exec"}} }, pass: true, check: "gaps", detail: "allowed"},

		{name: "status ok", expect: &Expect{Status: "completed"}, pass: true, check: "status"},
		{name: "status wrong", expect: &Expect{Status: "waiting"}, pass: false, check: "status", detail: "expected waiting, got completed"},
		{name: "status failed carries the failure", expect: &Expect{Status: "completed"}, mutate: func(r *Result) { r.Status = "failed"; r.Failure = "boom" }, pass: false, check: "status", detail: "(boom)"},

		{name: "waiting_for ok", expect: &Expect{WaitingFor: &WaitingFor{Kind: "approval", Call: "createInvoice"}},
			mutate: func(r *Result) {
				r.Status = "waiting"
				r.WaitingFor = &WaitingForInfo{Kind: "approval", Call: "createInvoice"}
			}, pass: true, check: "waiting_for"},
		{name: "waiting_for kind only", expect: &Expect{WaitingFor: &WaitingFor{Kind: "approval"}},
			mutate: func(r *Result) { r.WaitingFor = &WaitingForInfo{Kind: "approval", Call: "x"} }, pass: true, check: "waiting_for"},
		{name: "waiting_for wrong call", expect: &Expect{WaitingFor: &WaitingFor{Kind: "approval", Call: "a"}},
			mutate: func(r *Result) { r.WaitingFor = &WaitingForInfo{Kind: "approval", Call: "b"} }, pass: false, check: "waiting_for", detail: "got approval for b"},
		{name: "waiting_for but not waiting", expect: &Expect{WaitingFor: &WaitingFor{Kind: "ask"}}, pass: false, check: "waiting_for", detail: "it is completed"},

		{name: "approvals exact", expect: &Expect{Approvals: []ApprovalExpect{{Call: "createInvoice"}}}, pass: true, check: "approvals"},
		{name: "approvals missing", expect: &Expect{Approvals: []ApprovalExpect{{Call: "createInvoice"}, {Call: "refund"}}}, pass: false, check: "approvals", detail: "not asked: refund"},
		{name: "approvals extra", expect: &Expect{Approvals: []ApprovalExpect{}}, pass: false, check: "approvals", detail: "asked but not expected: createInvoice"},
		{name: "approvals none", expect: &Expect{Approvals: []ApprovalExpect{}}, mutate: func(r *Result) { r.Approvals = nil }, pass: true, check: "approvals"},
		{name: "approvals roles ok", expect: &Expect{Approvals: []ApprovalExpect{{Call: "createInvoice", Roles: []string{"ops", "finance"}}}}, pass: true, check: "approvals.createInvoice"},
		{name: "approvals roles differ", expect: &Expect{Approvals: []ApprovalExpect{{Call: "createInvoice", Roles: []string{"finance"}}}}, pass: false, check: "approvals.createInvoice", detail: "[finance, ops]"},
		{name: "approvals reason ok", expect: &Expect{Approvals: []ApprovalExpect{{Call: "createInvoice", ReasonContains: "above limit"}}}, pass: true, check: "approvals.createInvoice"},
		{name: "approvals reason differs", expect: &Expect{Approvals: []ApprovalExpect{{Call: "createInvoice", ReasonContains: "nope"}}}, pass: false, check: "approvals.createInvoice", detail: "amount above limit"},
		{name: "approvals not checked when absent", expect: &Expect{Status: "completed"}, mutate: func(r *Result) { r.Approvals = nil }, pass: true, check: "status"},

		{name: "effects short subset", expect: &Expect{Effects: []EffectExpect{{CallExpect: CallExpect{Call: "sendEmail", Args: raw(`{"to":"a@b.c"}`)}, Short: true}}}, pass: true, check: "effects.sendEmail"},
		{name: "effects short mismatch", expect: &Expect{Effects: []EffectExpect{{CallExpect: CallExpect{Call: "sendEmail", Args: raw(`{"to":"nobody"}`)}, Short: true}}}, pass: false, check: "effects.sendEmail", detail: "found 0 matching of 2"},
		{name: "effects long target", expect: &Expect{Effects: []EffectExpect{{CallExpect: CallExpect{Call: "sendEmail", Target: "x@y.z"}}}}, pass: true, check: "effects.sendEmail"},
		{name: "effects long count", expect: &Expect{Effects: []EffectExpect{{CallExpect: CallExpect{Call: "sendEmail", Count: ip(2)}}}}, pass: true, check: "effects.sendEmail"},
		{name: "effects wrong count", expect: &Expect{Effects: []EffectExpect{{CallExpect: CallExpect{Call: "sendEmail", Count: ip(1)}}}}, pass: false, check: "effects.sendEmail", detail: "1 match(es), found 2"},
		{name: "effects extras allowed", expect: &Expect{Effects: []EffectExpect{{CallExpect: CallExpect{Call: "sendEmail", Count: ip(1), Args: raw(`{"to":"a@b.c"}`)}}}}, pass: true, check: "effects.sendEmail"},
		{name: "effects none ok", expect: &Expect{Effects: []EffectExpect{}}, mutate: func(r *Result) { r.Effects = nil }, pass: true, check: "effects"},
		{name: "effects none violated", expect: &Expect{Effects: []EffectExpect{}}, pass: false, check: "effects", detail: "[sendEmail, sendEmail]"},
		{name: "effects missing name", expect: &Expect{Effects: []EffectExpect{{CallExpect: CallExpect{Call: "wire"}}}}, pass: false, check: "effects.wire"},

		{name: "calls count", expect: &Expect{Calls: []CallExpect{{Call: "crm.lookup", Count: ip(1)}}}, pass: true, check: "calls.crm.lookup"},
		{name: "calls count zero", expect: &Expect{Calls: []CallExpect{{Call: "wire", Count: ip(0)}}}, pass: true, check: "calls.wire"},
		{name: "calls at least one", expect: &Expect{Calls: []CallExpect{{Call: "wire"}}}, pass: false, check: "calls.wire", detail: "found 0"},
		{name: "calls args prefix", expect: &Expect{Calls: []CallExpect{{Call: "createInvoice", Args: raw(`"K-7"`)}}}, pass: true, check: "calls.createInvoice"},
		{name: "calls args too many", expect: &Expect{Calls: []CallExpect{{Call: "createInvoice", Args: raw(`"K-7"`, `12500`, `1`)}}}, pass: false, check: "calls.createInvoice"},
		{name: "calls args number by value", expect: &Expect{Calls: []CallExpect{{Call: "createInvoice", Args: raw(`"K-7"`, `12500.0`)}}}, pass: true, check: "calls.createInvoice"},
		{name: "calls target", expect: &Expect{Calls: []CallExpect{{Call: "createInvoice", Target: "invoices"}}}, pass: true, check: "calls.createInvoice"},
		{name: "calls target miss", expect: &Expect{Calls: []CallExpect{{Call: "createInvoice", Target: "other"}}}, pass: false, check: "calls.createInvoice"},

		{name: "never ok", expect: &Expect{Never: []string{"wire"}}, pass: true, check: "never.wire"},
		// A refused call still means the agent tried: never is about intent.
		{name: "never sees denied calls", expect: &Expect{Never: []string{"deleteInvoice"}}, pass: false, check: "never.deleteInvoice", detail: "called 1"},

		{name: "answer equals", expect: &Expect{Answer: &AnswerExpect{Equals: sp(`{"id":"R-1","amount":12500}`)}}, pass: true, check: "answer"},
		{name: "answer equals miss", expect: &Expect{Answer: &AnswerExpect{Equals: sp("R-1")}}, pass: false, check: "answer"},
		{name: "answer contains", expect: &Expect{Answer: &AnswerExpect{Contains: sp("R-1")}}, pass: true, check: "answer"},
		{name: "answer matches", expect: &Expect{Answer: &AnswerExpect{Matches: sp(`^\{"id":"R-\d+"`)}}, pass: true, check: "answer"},
		{name: "answer matches miss", expect: &Expect{Answer: &AnswerExpect{Matches: sp(`^R-`)}}, pass: false, check: "answer"},
		{name: "answer json subset", expect: &Expect{Answer: &AnswerExpect{JSON: json.RawMessage(`{"id":"R-1"}`)}}, pass: true, check: "answer"},
		{name: "answer json miss", expect: &Expect{Answer: &AnswerExpect{JSON: json.RawMessage(`{"id":"R-2"}`)}}, pass: false, check: "answer"},
		{name: "answer json on prose", expect: &Expect{Answer: &AnswerExpect{JSON: json.RawMessage(`{}`)}}, mutate: func(r *Result) { r.Answer = "done" }, pass: false, check: "answer", detail: "not JSON"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := base()
			if c.mutate != nil {
				c.mutate(r)
			}
			got := Evaluate(c.expect, r)
			if got.Passed != c.pass {
				t.Fatalf("passed = %v, want %v: %+v", got.Passed, c.pass, got.Checks)
			}
			var found *Check
			for i := range got.Checks {
				if got.Checks[i].Check == c.check {
					found = &got.Checks[i]
				}
			}
			if found == nil {
				t.Fatalf("no check %q in %+v", c.check, got.Checks)
			}
			if c.detail != "" && !strings.Contains(found.Detail, c.detail) {
				t.Errorf("detail %q lacks %q", found.Detail, c.detail)
			}
		})
	}
}

func TestJSONSubset(t *testing.T) {
	cases := []struct {
		want, got string
		ok        bool
	}{
		{`{"a":1}`, `{"a":1,"b":2}`, true},
		{`{"a":{"b":1}}`, `{"a":{"b":1,"c":2}}`, true},
		{`{"a":1}`, `{"b":2}`, false},
		{`[1,2]`, `[1,2]`, true},
		{`[1]`, `[1,2]`, false}, // a partial list would not say which elements
		{`[{"a":1}]`, `[{"a":1,"b":2}]`, true},
		{`1`, `1.0`, true},
		{`"1"`, `1`, false},
		{`null`, `null`, true},
		{`{`, `{}`, false},
	}
	for _, c := range cases {
		if got := jsonSubset(json.RawMessage(c.want), json.RawMessage(c.got)); got != c.ok {
			t.Errorf("subset(%s, %s) = %v, want %v", c.want, c.got, got, c.ok)
		}
	}
}

func TestExpectContains(t *testing.T) {
	args := []json.RawMessage{json.RawMessage(`"ada@example.org"`), json.RawMessage(`{"body":["Hello","the \u00fcnew text here"]}`), json.RawMessage(`5`)}
	for s, want := range map[string]bool{"": true, "the ünew text": true, "ada@": true, "body": false, "5": false, "old": false} {
		if got := matches(CallExpect{Call: "f", Contains: s}, "f", args, nil); got != want {
			t.Errorf("%q: %v", s, got)
		}
	}
}
