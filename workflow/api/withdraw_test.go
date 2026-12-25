package api_test

import (
	"net/http"
	"testing"
)

func TestWithdrawOverHTTP(t *testing.T) {
	e := newEnv(t, true, 0)
	tok := e.tokenA
	e.call(tok, "PUT", "/v1/definitions/offer", map[string]any{"kind": "workflow", "code": `return review("sales", { a: 1 }).withdrawn;`}, nil)
	var a struct{ ID string }
	e.call(tok, "POST", "/v1/agents", map[string]any{"definition": "offer", "input": nil}, &a)
	e.waitStatus(tok, a.ID, "waiting")
	var l struct{ Approvals []struct{ ID string } }
	e.call(tok, "GET", "/v1/approvals?status=pending", nil, &l)
	path := "/v1/approvals/" + l.Approvals[0].ID + "/withdraw"
	for _, tc := range []struct {
		token string
		want  int
	}{
		{e.tokenB, http.StatusNotFound}, {e.principal("nora", "legal"), http.StatusForbidden},
		{tok, http.StatusOK}, {tok, http.StatusConflict},
	} {
		if c := e.call(tc.token, "POST", path, map[string]string{"reason": "called"}, nil); c != tc.want {
			t.Errorf("withdraw = %d, want %d", c, tc.want)
		}
	}
	e.waitStatus(tok, a.ID, "completed")
	if c := e.call(tok, "POST", "/v1/effects/00000000-0000-0000-0000-000000000000/cancel", nil, nil); c != http.StatusNotFound {
		t.Errorf("cancel of no delivery = %d", c)
	}
}
