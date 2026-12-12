package api_test

import (
	"context"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

// principal makes a principal of tenant A and returns its token.
func (e *env) principal(name string, roles ...string) string {
	e.t.Helper()
	_, tok, err := e.eng.CreatePrincipal(context.Background(), e.tenA.ID, name, roles)
	if err != nil {
		e.t.Fatal(err)
	}
	return tok
}

func (e *env) setPolicy(policy string) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), `UPDATE tenants SET policy = $2::json WHERE id = $1`, e.tenA.ID, policy); err != nil {
		e.t.Fatal(err)
	}
}

// waitingApproval starts an agent that stops at countSend and returns the
// agent and its approval id.
func (e *env) waitingApproval() (agent, approval string) {
	e.t.Helper()
	e.define(e.tokenA, "d", "countWrite", "countSend")
	ag := e.start(e.tokenA, "d", "go")
	e.waitStatus(e.tokenA, ag.ID, "waiting")
	var list struct {
		Approvals []struct{ ID string }
	}
	if code := e.call(e.tokenA, "GET", "/v1/approvals?status=pending", nil, &list); code != 200 || len(list.Approvals) != 1 {
		e.t.Fatalf("pending approvals = %d %+v", code, list)
	}
	return ag.ID, list.Approvals[0].ID
}

func (e *env) approval(id string) (status, by string) {
	e.t.Helper()
	var list struct {
		Approvals []struct {
			ID        string
			Status    string
			DecidedBy string `json:"decided_by"`
		}
	}
	e.call(e.tokenA, "GET", "/v1/approvals", nil, &list)
	for _, a := range list.Approvals {
		if a.ID == id {
			return a.Status, a.DecidedBy
		}
	}
	e.t.Fatalf("approval %s not listed", id)
	return
}

func TestPrincipalWithoutTheRoleCannotDecide(t *testing.T) {
	e := newEnv(t, true, 0, fakellm.Script(writeThenSend))
	agent, ap := e.waitingApproval()
	nobody := e.principal("nora")
	if code := e.call(nobody, "POST", "/v1/approvals/"+ap, map[string]bool{"approve": true}, nil); code != 403 {
		t.Fatalf("a principal without roles decided: %d, want 403", code)
	}
	if st, _ := e.approval(ap); st != "pending" {
		t.Fatalf("approval is %s after a refused decision, want pending", st)
	}
	// Roles that do not match the default (approver) are no better.
	other := e.principal("olga", "finance")
	if code := e.call(other, "POST", "/v1/approvals/"+ap, map[string]bool{"approve": true}, nil); code != 403 {
		t.Fatalf("finance decided with no rule naming it: %d, want 403", code)
	}

	appr := e.principal("alice", "approver")
	if code := e.call(appr, "POST", "/v1/approvals/"+ap, map[string]bool{"approve": true}, nil, "X-Actor", "mallory"); code != 200 {
		t.Fatalf("approver decide = %d, want 200", code)
	}
	e.waitStatus(e.tokenA, agent, "completed")
	// A principal's own name is the record: X-Actor is only for the tenant token.
	if st, by := e.approval(ap); st != "approved" || by != "alice" {
		t.Fatalf("approval = %s by %q, want approved by alice", st, by)
	}
}

func TestFunctionRuleBeatsClassRule(t *testing.T) {
	e := newEnv(t, true, 0, fakellm.Script(writeThenSend))
	e.setPolicy(`{"approvers":[
		{"functions":["countSend"],"roles":["finance"]},
		{"classes":["irreversible"],"roles":["approver"]}]}`)
	agent, ap := e.waitingApproval()
	generic := e.principal("gina", "approver")
	if code := e.call(generic, "POST", "/v1/approvals/"+ap, map[string]bool{"approve": true}, nil); code != 403 {
		t.Fatalf("class-rule role decided a function-rule call: %d, want 403", code)
	}
	fin := e.principal("fred", "finance")
	if code := e.call(fin, "POST", "/v1/approvals/"+ap, map[string]bool{"approve": true}, nil); code != 200 {
		t.Fatalf("finance decide = %d, want 200", code)
	}
	e.waitStatus(e.tokenA, agent, "completed")
	if st, by := e.approval(ap); st != "approved" || by != "fred" {
		t.Fatalf("approval = %s by %q", st, by)
	}
}

func TestAdminDecidesAnythingAndRecordsXActor(t *testing.T) {
	e := newEnv(t, true, 0, fakellm.Script(writeThenSend))
	e.setPolicy(`{"approvers":[{"roles":["finance"]}]}`)
	agent, ap := e.waitingApproval()
	if code := e.call(e.tokenA, "POST", "/v1/approvals/"+ap, map[string]bool{"approve": true}, nil, "X-Actor", "alice"); code != 200 {
		t.Fatalf("admin decide = %d", code)
	}
	e.waitStatus(e.tokenA, agent, "completed")
	if _, by := e.approval(ap); by != "tenant:alice" {
		t.Fatalf("decided_by = %q, want tenant:alice", by)
	}
}

func TestRevokedPrincipalIs401(t *testing.T) {
	e := newEnv(t, false, 0)
	tok := e.principal("rita", "approver")
	if code := e.call(tok, "GET", "/v1/agents", nil, nil); code != 200 {
		t.Fatalf("principal GET = %d, want 200", code)
	}
	if err := e.eng.RevokePrincipal(context.Background(), e.tenA.ID, "rita"); err != nil {
		t.Fatal(err)
	}
	if code := e.call(tok, "GET", "/v1/agents", nil, nil); code != 401 {
		t.Fatalf("revoked principal = %d, want 401", code)
	}
}

func TestPrincipalOfAnotherTenantSeesNotFound(t *testing.T) {
	e := newEnv(t, true, 0, fakellm.Script(writeThenSend))
	_, ap := e.waitingApproval()
	ten, _, err := e.eng.CreateTenant(context.Background(), "d")
	if err != nil {
		t.Fatal(err)
	}
	_, tok, err := e.eng.CreatePrincipal(context.Background(), ten.ID, "eve", []string{"approver"})
	if err != nil {
		t.Fatal(err)
	}
	if code := e.call(tok, "POST", "/v1/approvals/"+ap, map[string]bool{"approve": true}, nil); code != 404 {
		t.Fatalf("other tenant's principal = %d, want 404", code)
	}
}

func TestPrincipalsAreRefusedOnAdminRoutes(t *testing.T) {
	e := newEnv(t, false, 0)
	e.define(e.tokenA, "d")
	ag := e.start(e.tokenA, "d", "hi")
	p := e.principal("pat", "approver")
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/v1/agents", map[string]string{"definition": "d", "message": "x"}},
		{"POST", "/v1/agents/" + ag.ID + "/messages", map[string]string{"message": "x"}},
		{"POST", "/v1/agents/" + ag.ID + "/pause", nil},
		{"POST", "/v1/agents/" + ag.ID + "/resume", nil},
		{"POST", "/v1/agents/" + ag.ID + "/kill", nil},
		{"PUT", "/v1/definitions/d2", map[string]string{"model": "m"}},
	} {
		if code := e.call(p, tc.method, tc.path, tc.body, nil); code != 403 {
			t.Errorf("principal %s %s = %d, want 403", tc.method, tc.path, code)
		}
	}
	// Reads are open to principals.
	for _, path := range []string{"/v1/agents", "/v1/agents/" + ag.ID, "/v1/agents/" + ag.ID + "/steps", "/v1/approvals"} {
		if code := e.call(p, "GET", path, nil, nil); code != 200 {
			t.Errorf("principal GET %s = %d, want 200", path, code)
		}
	}
	// The agent is untouched.
	var a agentView
	e.call(e.tokenA, "GET", "/v1/agents/"+ag.ID, nil, &a)
	if a.Status != "running" {
		t.Errorf("agent is %s after refused controls, want running", a.Status)
	}
}

func TestPrincipalAnswersInputAsItself(t *testing.T) {
	e := newEnv(t, true, 0, fakellm.Script(`const v = ask({type: "text", message: "name?"}); answer("hello " + v)`))
	e.define(e.tokenA, "d")
	ag := e.start(e.tokenA, "d", "go")
	e.waitStatus(e.tokenA, ag.ID, "waiting")
	p := e.principal("ivy")
	if code := e.call(p, "POST", "/v1/agents/"+ag.ID+"/input", map[string]any{"value": "world"}, nil); code != 200 {
		t.Fatalf("principal answer = %d, want 200", code)
	}
	e.waitStatus(e.tokenA, ag.ID, "completed")
}

func TestDuplicatePrincipalNameIsReadable(t *testing.T) {
	e := newEnv(t, false, 0)
	e.principal("dup")
	_, _, err := e.eng.CreatePrincipal(context.Background(), e.tenA.ID, "dup", nil)
	if err == nil || err.Error() != "principal dup already exists in this tenant" {
		t.Fatalf("err = %v, want the readable duplicate message", err)
	}
}
