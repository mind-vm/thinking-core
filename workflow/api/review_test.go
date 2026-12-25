package api_test

import (
	"net/http"
	"testing"
)

func TestReviewOverHTTP(t *testing.T) {
	e := newEnv(t, true, 0)
	tok := e.tokenA
	if c := e.call(tok, "PUT", "/v1/definitions/offer", map[string]any{
		"kind": "workflow",
		"code": `const r = review("sales", { to: "ada", body: "teh" }, { edit: ["body"] }); return r.data;`,
	}, nil); c != http.StatusCreated {
		t.Fatalf("PUT workflow = %d", c)
	}
	var a struct {
		ID     string
		Output *string
	}
	e.call(tok, "POST", "/v1/agents", map[string]any{"definition": "offer", "input": nil}, &a)
	e.waitStatus(tok, a.ID, "waiting")
	type list struct {
		Approvals []struct {
			ID       string
			Editable []string
			Edits    map[string]any
		}
	}
	var l list
	e.call(tok, "GET", "/v1/approvals?status=pending", nil, &l)
	if len(l.Approvals) != 1 || len(l.Approvals[0].Editable) != 1 || l.Approvals[0].Editable[0] != "body" {
		t.Fatalf("pending = %+v", l.Approvals)
	}
	path, sam := "/v1/approvals/"+l.Approvals[0].ID, e.principal("sam", "sales")
	if c := e.call(sam, "POST", path, map[string]any{"approve": true, "edits": map[string]any{"to": "eve"}}, nil); c != http.StatusBadRequest {
		t.Fatalf("a field that is not open = %d, want 400", c)
	}
	if c := e.call(sam, "POST", path, map[string]any{"approve": true, "edits": map[string]any{"body": "the"}}, nil); c != http.StatusOK {
		t.Fatalf("decide = %d", c)
	}
	e.waitStatus(tok, a.ID, "completed")
	e.call(tok, "GET", "/v1/agents/"+a.ID, nil, &a)
	if *a.Output != `{"body":"the","to":"ada"}` {
		t.Errorf("output = %s", *a.Output)
	}
	l = list{}
	e.call(tok, "GET", "/v1/approvals?status=approved", nil, &l)
	if len(l.Approvals) != 1 || l.Approvals[0].Edits["body"] != "the" {
		t.Errorf("approved = %+v", l.Approvals)
	}
}
