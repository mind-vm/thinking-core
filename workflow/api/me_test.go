package api_test

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow"
)

func TestMe(t *testing.T) {
	e := newEnv(t, false, 0)
	alice := e.principal("alice", "approver", "finance")
	nobody := e.principal("nora")

	type me struct {
		Name   string
		Admin  bool
		Roles  []string
		Tenant struct{ ID, Name string }
	}
	var got me
	if code := e.call(e.tokenA, "GET", "/v1/me", nil, &got, "X-Actor", "ops"); code != http.StatusOK ||
		got.Name != "tenant:ops" || !got.Admin || got.Roles == nil || len(got.Roles) != 0 ||
		got.Tenant.ID != e.tenA.ID || got.Tenant.Name != "a" {
		t.Fatalf("tenant token = %d %+v", code, got)
	}
	got = me{}
	if code := e.call(e.tokenA, "GET", "/v1/me", nil, &got); code != http.StatusOK || got.Name != "tenant" {
		t.Fatalf("tenant token without X-Actor = %d %+v", code, got)
	}
	got = me{}
	if code := e.call(alice, "GET", "/v1/me", nil, &got, "X-Actor", "mallory"); code != http.StatusOK ||
		got.Name != "alice" || got.Admin || !reflect.DeepEqual(got.Roles, []string{"approver", "finance"}) || got.Tenant.Name != "a" {
		t.Fatalf("principal = %d %+v", code, got)
	}
	var raw map[string]any
	if code := e.call(nobody, "GET", "/v1/me", nil, &raw); code != http.StatusOK ||
		raw["roles"] == nil || len(raw["roles"].([]any)) != 0 || raw["name"] != "nora" {
		t.Fatalf("principal without roles = %d %v", code, raw)
	}
	for _, tok := range []string{e.tokenA, alice} {
		_, _, body := e.get(tok, "/v1/me")
		if strings.Contains(body, tok) || strings.Contains(body, "token") {
			t.Errorf("/v1/me leaks the token: %s", body)
		}
	}
	if code := e.call("", "GET", "/v1/me", nil, nil); code != http.StatusUnauthorized {
		t.Errorf("no token = %d, want 401", code)
	}
	if code := e.call("nope", "GET", "/v1/me", nil, nil); code != http.StatusUnauthorized {
		t.Errorf("unknown token = %d, want 401", code)
	}
}

func TestListWorkflows(t *testing.T) {
	e := newEnv(t, false, 0)
	e.define(e.tokenA, "clerk")
	pub := func(tok, id, desc, code string) {
		t.Helper()
		if c := e.call(tok, "PUT", "/v1/definitions/"+id, map[string]any{"kind": "workflow", "description": desc, "code": code}, nil); c != http.StatusCreated {
			t.Fatalf("PUT %s = %d", id, c)
		}
	}
	pub(e.tokenA, "zeta", "last", "return 1;")
	pub(e.tokenA, "alpha", "first", "return 1;")
	pub(e.tokenA, "alpha", "first, revised", "return 2;")
	pub(e.tokenB, "foreign", "not ours", "return 1;")

	type item struct {
		ID          string `json:"id"`
		Description string `json:"description"`
		Version     int    `json:"version"`
		CodeHash    string `json:"code_hash"`
		PublishedAt string `json:"published_at"`
		OpenCase    bool   `json:"open_case"`
	}
	var out struct{ Workflows []item }
	if code := e.call(e.tokenA, "GET", "/v1/workflows", nil, &out); code != http.StatusOK {
		t.Fatalf("GET /v1/workflows = %d", code)
	}
	ws := out.Workflows
	if len(ws) != 2 || ws[0].ID != "alpha" || ws[1].ID != "zeta" {
		t.Fatalf("workflows = %+v, want alpha then zeta (no agent, no foreign tenant)", ws)
	}
	if ws[0].Version != 2 || ws[0].Description != "first, revised" || ws[1].Version != 1 || ws[0].OpenCase {
		t.Errorf("alpha = %+v, zeta = %+v", ws[0], ws[1])
	}
	if ws[0].CodeHash == "" || ws[0].CodeHash == ws[1].CodeHash {
		t.Errorf("code_hash empty: %+v", ws[0])
	}
	if !strings.HasSuffix(ws[0].PublishedAt, "Z") {
		t.Errorf("published_at %q is not UTC", ws[0].PublishedAt)
	}

	// An open authoring case for a workflow shows on it, a closed one does not.
	author := workflow.Actor{Name: "ann", Roles: []string{workflow.AuthorRole}}
	if _, err := e.eng.OpenCase(context.Background(), e.tenA.ID, author, workflow.OpenCaseSpec{DefinitionID: "zeta", Intent: "x", Criteria: []string{"a"}}); err != nil {
		t.Fatal(err)
	}
	out.Workflows = nil
	e.call(e.tokenA, "GET", "/v1/workflows", nil, &out)
	if len(out.Workflows) != 2 || out.Workflows[0].OpenCase || !out.Workflows[1].OpenCase {
		t.Errorf("open_case = %+v", out.Workflows)
	}

	// Another tenant sees only its own.
	var b struct{ Workflows []item }
	e.call(e.tokenB, "GET", "/v1/workflows", nil, &b)
	if len(b.Workflows) != 1 || b.Workflows[0].ID != "foreign" {
		t.Errorf("tenant b = %+v", b.Workflows)
	}

	// Like the diagram, any token of the tenant may read the list, a principal
	// without roles included; without a token it is 401.
	nobody := e.principal("nora")
	var n struct{ Workflows []item }
	if code := e.call(nobody, "GET", "/v1/workflows", nil, &n); code != http.StatusOK || len(n.Workflows) != 2 {
		t.Errorf("principal without roles = %d %+v", code, n.Workflows)
	}
	if code := e.call("", "GET", "/v1/workflows", nil, nil); code != http.StatusUnauthorized {
		t.Errorf("no token = %d, want 401", code)
	}

	// A tenant with no workflows gets an empty array, not null.
	e2 := newEnv(t, false, 0)
	_, _, body := e2.get(e2.tokenA, "/v1/workflows")
	if strings.TrimSpace(body) != `{"workflows":[]}` {
		t.Errorf("empty list = %s", body)
	}
}
