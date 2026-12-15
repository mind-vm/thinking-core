package api_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/diagram"
)

type editAnswer struct {
	Case struct {
		ID     string `json:"id"`
		Origin string `json:"origin"`
	} `json:"case"`
	Edit struct {
		ID       string `json:"id"`
		By       string `json:"by"`
		Via      string `json:"via"`
		CodeHash string `json:"code_hash"`
		Seq      int    `json:"seq"`
	} `json:"edit"`
	Diagram diagram.Envelope `json:"diagram"`
	Next    string           `json:"next"`
}

func baseHash(t *testing.T, e *authEnv) string {
	t.Helper()
	var env diagram.Envelope
	if code := e.call(e.alice, "GET", "/v1/workflows/wf/diagram", nil, &env); code != 200 {
		t.Fatalf("GET diagram = %d", code)
	}
	return env.Meta.CodeHash
}

func thresholdBody(hash string, value int) map[string]any {
	return map[string]any{"base_version": 1, "code_hash": hash,
		"edits": []any{map[string]any{"op": "set_threshold", "node": "a/branch:groß", "value": value}}}
}

func hasEdits(env diagram.Envelope) bool {
	for _, n := range env.Diagram.Nodes {
		if _, ok := n.Data["edits"]; ok {
			return true
		}
	}
	return false
}

func TestEditRoutes_GuardMatrix(t *testing.T) {
	e := authoringEnv(t)
	hash := baseHash(t, e)
	body := thresholdBody(hash, 30)
	for name, tc := range map[string]struct {
		tok  string
		want int
	}{
		"publisher": {e.pat, http.StatusForbidden},
		"no token":  {"", http.StatusUnauthorized},
		"author":    {e.alice, http.StatusCreated},
	} {
		var out editAnswer
		if code := e.call(tc.tok, "POST", "/v1/workflows/wf/edits", body, &out); code != tc.want {
			t.Fatalf("%s: POST edits = %d, want %d", name, code, tc.want)
		}
		if name == "author" {
			if out.Edit.By != "alice" || out.Edit.Via != "api" || out.Case.Origin != "diagram" || out.Edit.Seq != 1 {
				t.Fatalf("edit = %+v case = %+v", out.Edit, out.Case)
			}
			if out.Next == "" {
				t.Fatalf("next = %q", out.Next)
			}
		}
	}
}

func TestEditRoutes_ReaderAndDraftDiagram(t *testing.T) {
	e := authoringEnv(t)
	hash := baseHash(t, e)
	var out editAnswer
	if code := e.call(e.alice, "POST", "/v1/workflows/wf/edits", thresholdBody(hash, 30), &out); code != 201 {
		t.Fatalf("POST edits = %d", code)
	}
	if out.Diagram.Meta.CodeHash != out.Edit.CodeHash || out.Edit.CodeHash == hash {
		t.Fatalf("answer diagram hash %q, edit hash %q, base %q", out.Diagram.Meta.CodeHash, out.Edit.CodeHash, hash)
	}
	if !hasEdits(out.Diagram) {
		t.Fatal("the answer's diagram offers no data.edits")
	}
	path := "/v1/authoring/cases/" + out.Case.ID + "/diagram"
	for _, tok := range []string{e.alice, e.pat} {
		var env diagram.Envelope
		if code := e.call(tok, "GET", path, nil, &env); code != 200 {
			t.Fatalf("GET draft diagram = %d", code)
		}
		if env.Meta.CodeHash != out.Edit.CodeHash || !hasEdits(env) {
			t.Fatalf("draft diagram hash %q (want %q), edits offered %v", env.Meta.CodeHash, out.Edit.CodeHash, hasEdits(env))
		}
	}
	if code := e.call("", "GET", path, nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("GET without token = %d", code)
	}
}

func TestEditRoutes_RefusalsAreMapped(t *testing.T) {
	e := authoringEnv(t)
	hash := baseHash(t, e)

	var refusal struct {
		Error string `json:"error"`
		Code  string `json:"code"`
		Node  string `json:"node"`
		Index int    `json:"index"`
	}
	bad := map[string]any{"base_version": 1, "code_hash": hash, "edits": []any{
		map[string]any{"op": "set_threshold", "node": "a/branch:groß", "value": 30},
		map[string]any{"op": "add_approval", "node": "/agent:klassifizieren", "position": "after", "role": "nobody", "ttl": "2d"}}}
	if code := e.call(e.alice, "POST", "/v1/workflows/wf/edits", bad, &refusal); code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown role = %d %+v", code, refusal)
	}
	if refusal.Code != "unknown_role" || refusal.Index != 1 || refusal.Node != "/agent:klassifizieren" || refusal.Error == "" {
		t.Fatalf("422 body = %+v", refusal)
	}

	// A base that is not the latest version: someone published version 2.
	if code := e.call(e.tokenA, "PUT", "/v1/definitions/wf", map[string]any{"kind": "workflow", "code": authDraftCode, "agents": []string{"klassifizieren"}}, nil); code != http.StatusCreated {
		t.Fatalf("PUT v2 = %d", code)
	}
	var conflict struct {
		Error string `json:"error"`
	}
	if code := e.call(e.alice, "POST", "/v1/workflows/wf/edits", thresholdBody(hash, 30), &conflict); code != http.StatusConflict {
		t.Fatalf("stale base = %d %+v", code, conflict)
	}
	if want := "version 2 of wf was published since you loaded version 1; reload the diagram and edit again"; !strings.HasSuffix(conflict.Error, want) {
		t.Fatalf("409 message = %q, want suffix %q", conflict.Error, want)
	}
}

func TestEditRoutes_IdempotencyKey(t *testing.T) {
	e := authoringEnv(t)
	hash := baseHash(t, e)
	var first, again editAnswer
	hdr := []string{"Idempotency-Key", "edit-1"}
	if code := e.call(e.alice, "POST", "/v1/workflows/wf/edits", thresholdBody(hash, 30), &first, hdr...); code != 201 {
		t.Fatalf("first = %d", code)
	}
	if code := e.call(e.alice, "POST", "/v1/workflows/wf/edits", thresholdBody(hash, 30), &again, hdr...); code != 201 || again.Edit.ID != first.Edit.ID {
		t.Fatalf("retry = %d, edit %q, first %q", code, again.Edit.ID, first.Edit.ID)
	}
	var reuse struct {
		Error string `json:"error"`
	}
	if code := e.call(e.alice, "POST", "/v1/workflows/wf/edits", thresholdBody(hash, 31), &reuse, hdr...); code != http.StatusConflict ||
		!strings.Contains(reuse.Error, "Idempotency-Key was used for another request") {
		t.Fatalf("reuse = %d %q", code, reuse.Error)
	}
}

func TestEditRoutes_FollowUpProposeWithdraw(t *testing.T) {
	e := authoringEnv(t)
	hash := baseHash(t, e)
	var first, second editAnswer
	if code := e.call(e.alice, "POST", "/v1/workflows/wf/edits", thresholdBody(hash, 30), &first); code != 201 {
		t.Fatalf("first = %d", code)
	}
	follow := map[string]any{"code_hash": first.Edit.CodeHash,
		"edits": []any{map[string]any{"op": "set_threshold", "node": "a/branch:groß", "value": 40}}}
	path := "/v1/authoring/cases/" + first.Case.ID
	if code := e.call(e.pat, "POST", path+"/edits", follow, nil); code != http.StatusForbidden {
		t.Fatalf("publisher follow-up = %d", code)
	}
	if code := e.call(e.alice, "POST", path+"/edits", follow, &second); code != 201 || second.Edit.Seq != 2 || second.Case.ID != first.Case.ID {
		t.Fatalf("follow-up = %d %+v", code, second.Edit)
	}
	// Proposing needs a confirmed case with scenarios, so here it is refused,
	// in words that say what is missing, and not a 500.
	var refused struct {
		Error string `json:"error"`
	}
	if code := e.call(e.alice, "POST", path+"/edits/propose", map[string]any{"code_hash": second.Edit.CodeHash}, &refused); code != http.StatusConflict {
		t.Fatalf("propose early = %d %q", code, refused.Error)
	}
	if code := e.call(e.pat, "POST", path+"/edits/propose", map[string]any{"code_hash": second.Edit.CodeHash}, nil); code != http.StatusForbidden {
		t.Fatalf("publisher propose = %d", code)
	}
	if code := e.call(e.pat, "POST", path+"/scenarios/withdraw", map[string]any{"names": []string{"x"}}, nil); code != http.StatusForbidden {
		t.Fatalf("publisher withdraw = %d", code)
	}
	if code := e.call(e.alice, "POST", path+"/scenarios/withdraw", map[string]any{"names": []string{"nope"}}, &refused); code != http.StatusBadRequest ||
		!strings.Contains(refused.Error, `has no carried scenario "nope"`) {
		t.Fatalf("withdraw unknown = %d %q", code, refused.Error)
	}
}
