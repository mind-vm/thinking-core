package api_test

import (
	"net/http"
	"testing"
)

// approve() over HTTP, with real principals: the role the script named is the
// role that may answer, the tenant's approver rules are not consulted, and the
// workflow reads the answer as a value.
func TestWorkflowApproveOverHTTP(t *testing.T) {
	e := newEnv(t, true, 0)
	tok := e.tokenA
	// A rule that would send every question to "approver".
	e.setPolicy(`{"approvers":[{"roles":["approver"]}]}`)

	code := e.call(tok, "PUT", "/v1/definitions/pay", map[string]any{
		"kind": "workflow",
		"code": "stage(\"ask\");\nconst ok = approve(\"finance\", { invoice: input.id });\nreturn { ok: ok };",
	}, nil)
	if code != http.StatusCreated {
		t.Fatalf("PUT workflow = %d", code)
	}

	run := func(decider string, approve bool, wantCode int) (out string) {
		t.Helper()
		var a struct {
			ID     string
			Output *string
		}
		if c := e.call(tok, "POST", "/v1/agents", map[string]any{"definition": "pay", "input": map[string]any{"id": "inv-1"}}, &a); c != http.StatusCreated {
			t.Fatalf("POST agent = %d", c)
		}
		e.waitStatus(tok, a.ID, "waiting")
		var list struct {
			Approvals []struct {
				ID, Func, Role, Status string
			}
		}
		e.call(tok, "GET", "/v1/approvals?status=pending", nil, &list)
		if len(list.Approvals) != 1 || list.Approvals[0].Func != "approve:finance" || list.Approvals[0].Role != "finance" {
			t.Fatalf("pending approvals = %+v", list.Approvals)
		}
		id := list.Approvals[0].ID
		if c := e.call(decider, "POST", "/v1/approvals/"+id, map[string]bool{"approve": approve}, nil); c != wantCode {
			t.Fatalf("decide = %d, want %d", c, wantCode)
		}
		if wantCode != http.StatusOK {
			return ""
		}
		e.waitStatus(tok, a.ID, "completed")
		e.call(tok, "GET", "/v1/agents/"+a.ID, nil, &a)
		return *a.Output
	}

	// The rule's role is refused, and the question stays open until the role it
	// was addressed to answers it.
	appr := e.principal("alice", "approver")
	fin := e.principal("fiona", "finance")
	var a struct{ ID string }
	e.call(tok, "POST", "/v1/agents", map[string]any{"definition": "pay", "input": map[string]any{"id": "x"}}, &a)
	e.waitStatus(tok, a.ID, "waiting")
	var list struct{ Approvals []struct{ ID string } }
	e.call(tok, "GET", "/v1/approvals?status=pending", nil, &list)
	if c := e.call(appr, "POST", "/v1/approvals/"+list.Approvals[0].ID, map[string]bool{"approve": true}, nil); c != http.StatusForbidden {
		t.Fatalf("approver decided a question for finance: %d, want 403", c)
	}
	if c := e.call(fin, "POST", "/v1/approvals/"+list.Approvals[0].ID, map[string]bool{"approve": true}, nil); c != http.StatusOK {
		t.Fatalf("finance decide = %d, want 200", c)
	}
	e.waitStatus(tok, a.ID, "completed")

	if got := run(fin, true, http.StatusOK); got != `{"ok":true}` {
		t.Fatalf("granted output = %s", got)
	}
	if got := run(fin, false, http.StatusOK); got != `{"ok":false}` {
		t.Fatalf("denied output = %s", got)
	}
}
