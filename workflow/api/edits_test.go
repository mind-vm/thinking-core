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
		// A publisher cannot edit, so the diagram does not offer edits to them.
		if want := tok == e.alice; env.Meta.CodeHash != out.Edit.CodeHash || hasEdits(env) != want {
			t.Fatalf("draft diagram hash %q (want %q), edits offered %v (want %v)", env.Meta.CodeHash, out.Edit.CodeHash, hasEdits(env), want)
		}
	}
	// A closed case takes no edit, so it offers none, even to its author.
	if code := e.call(e.alice, "POST", "/v1/authoring/cases/"+out.Case.ID+"/close", nil, nil); code != 200 {
		t.Fatalf("close = %d", code)
	}
	var closed diagram.Envelope
	if code := e.call(e.alice, "GET", path, nil, &closed); code != 200 || hasEdits(closed) || closed.Meta.CodeHash != out.Edit.CodeHash {
		t.Fatalf("closed case diagram = %d, edits offered %v", code, hasEdits(closed))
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

func TestEditRoutes_NotFoundNamesWhatIsMissing(t *testing.T) {
	e := authoringEnv(t)
	hash := baseHash(t, e)
	var body struct {
		Error string `json:"error"`
	}
	missing := thresholdBody(hash, 30)
	missing["base_version"] = 99
	if code := e.call(e.alice, "POST", "/v1/workflows/wf/edits", missing, &body); code != 404 ||
		body.Error != `definition "wf" has no version 99 (the latest is 1)` {
		t.Fatalf("unknown version = %d %q", code, body.Error)
	}
	if code := e.call(e.alice, "POST", "/v1/workflows/nope/edits", thresholdBody(hash, 30), &body); code != 404 || body.Error != `definition "nope"` {
		t.Fatalf("unknown workflow = %d %q", code, body.Error)
	}
	zero := thresholdBody(hash, 30)
	zero["base_version"] = 0
	if code := e.call(e.alice, "POST", "/v1/workflows/wf/edits", zero, &body); code != 400 ||
		!strings.Contains(body.Error, "name the base version you loaded") {
		t.Fatalf("version 0 = %d %q", code, body.Error)
	}
}

func TestEditRoutes_OtherTenantSeesNothing(t *testing.T) {
	e := authoringEnv(t)
	hash := baseHash(t, e)
	var first editAnswer
	if code := e.call(e.alice, "POST", "/v1/workflows/wf/edits", thresholdBody(hash, 30), &first); code != 201 {
		t.Fatalf("edit = %d", code)
	}
	c := "/v1/authoring/cases/" + first.Case.ID
	follow := map[string]any{"code_hash": first.Edit.CodeHash,
		"edits": []any{map[string]any{"op": "set_threshold", "node": "a/branch:groß", "value": 40}}}
	for _, r := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/v1/workflows/wf/edits", thresholdBody(hash, 30)},
		{"POST", c + "/edits", follow},
		{"POST", c + "/edits/propose", map[string]any{"code_hash": first.Edit.CodeHash}},
		{"POST", c + "/scenarios/withdraw", map[string]any{"names": []string{"x"}}},
		{"GET", c + "/diagram", nil},
	} {
		if code := e.call(e.tokenB, r.method, r.path, r.body, nil); code != http.StatusNotFound {
			t.Errorf("tenant B %s %s = %d, want 404", r.method, r.path, code)
		}
	}
}

func TestEditRoutes_FollowUpDiagramAndSpoofedFields(t *testing.T) {
	e := authoringEnv(t)
	hash := baseHash(t, e)
	var first, second editAnswer
	if code := e.call(e.alice, "POST", "/v1/workflows/wf/edits", thresholdBody(hash, 30), &first); code != 201 {
		t.Fatalf("first = %d", code)
	}
	path := "/v1/authoring/cases/" + first.Case.ID + "/edits"
	follow := map[string]any{"code_hash": first.Edit.CodeHash,
		"edits": []any{map[string]any{"op": "set_threshold", "node": "a/branch:groß", "value": 40}}}
	if code := e.call(e.alice, "POST", path, follow, &second); code != 201 {
		t.Fatalf("follow-up = %d", code)
	}
	if second.Diagram.Meta.CodeHash != second.Edit.CodeHash || second.Edit.CodeHash == first.Edit.CodeHash || !hasEdits(second.Diagram) {
		t.Fatalf("follow-up diagram hash %q, edit hash %q, first %q", second.Diagram.Meta.CodeHash, second.Edit.CodeHash, first.Edit.CodeHash)
	}
	// Who made an edit and through which door is the server's to say.
	for _, field := range []string{"via", "by"} {
		spoofed := map[string]any{"code_hash": second.Edit.CodeHash, field: "mcp", "edits": follow["edits"]}
		var body struct {
			Error string `json:"error"`
		}
		if code := e.call(e.alice, "POST", path, spoofed, &body); code != http.StatusBadRequest || !strings.Contains(body.Error, `unknown field "`+field+`"`) {
			t.Errorf("body field %s = %d %q", field, code, body.Error)
		}
	}
}

func TestEditRoutes_WithdrawCarriedScenario(t *testing.T) {
	e := authoringEnv(t)
	// Version 2 is published by a case that has scenarios, so an edit of it
	// carries them.
	c := e.confirmedCase()
	e.scenarios(c)
	p := e.proposal(c, authDraftCode)
	if got := e.waitChecked(p.ID); got.Status != "ready" {
		t.Fatalf("proposal is %s", got.Status)
	}
	if code := e.call(e.pia, "POST", "/v1/proposals/"+p.ID+"/publish", nil, nil); code != 200 {
		t.Fatalf("publish = %d", code)
	}
	var env diagram.Envelope
	if code := e.call(e.alice, "GET", "/v1/workflows/wf/diagram", nil, &env); code != 200 || env.Meta.Version != 2 {
		t.Fatalf("GET diagram = %d version %d", code, env.Meta.Version)
	}
	body := thresholdBody(env.Meta.CodeHash, 30)
	body["base_version"] = 2
	var out editAnswer
	if code := e.call(e.alice, "POST", "/v1/workflows/wf/edits", body, &out); code != 201 {
		t.Fatalf("edit of v2 = %d", code)
	}
	var withdrawn struct {
		Scenarios []struct {
			Carried  bool `json:"carried"`
			Scenario struct {
				Name string `json:"name"`
			} `json:"scenario"`
		} `json:"scenarios"`
		Withdrawn []struct {
			Name string `json:"name"`
			By   string `json:"by"`
		} `json:"withdrawn"`
	}
	path := "/v1/authoring/cases/" + out.Case.ID + "/scenarios/withdraw"
	if code := e.call(e.alice, "POST", path, map[string]any{"names": []string{"gross"}}, &withdrawn); code != 200 {
		t.Fatalf("withdraw = %d", code)
	}
	if len(withdrawn.Withdrawn) != 1 || withdrawn.Withdrawn[0].Name != "gross" || withdrawn.Withdrawn[0].By != "alice" || len(withdrawn.Scenarios) != 2 {
		t.Fatalf("after withdraw: %+v", withdrawn)
	}
	for _, s := range withdrawn.Scenarios {
		if s.Scenario.Name == "gross" || !s.Carried {
			t.Fatalf("scenario %q (carried %v) should have gone or stayed carried", s.Scenario.Name, s.Carried)
		}
	}
}

// The draft's Blueprint carries the edited value as the field's initial (the
// code's own value, which is what a consumer compares a change against), and
// offers no fields to a caller who may not edit, as the diagram offers no
// data.edits there.
func TestEditRoutes_DraftBlueprint(t *testing.T) {
	e := authoringEnv(t)
	hash := baseHash(t, e)
	var out editAnswer
	if code := e.call(e.alice, "POST", "/v1/workflows/wf/edits", thresholdBody(hash, 30), &out); code != 201 {
		t.Fatalf("POST edits = %d", code)
	}
	path := "/v1/authoring/cases/" + out.Case.ID + "/diagram?format=blueprint"
	var bp diagram.BlueprintEnvelope
	if code := e.call(e.alice, "GET", path, nil, &bp); code != 200 {
		t.Fatalf("GET draft blueprint = %d", code)
	}
	if bp.Meta.BlueprintVersion != 1 || bp.Meta.CodeHash != out.Edit.CodeHash || bp.Meta.Version != 1 {
		t.Errorf("meta = %+v, want the edit's hash %s", bp.Meta, out.Edit.CodeHash)
	}
	if got := fieldsOf(bp.Blueprint); len(got) != 1 || !strings.HasSuffix(got[0], "=30") {
		t.Errorf("fields = %q, want one with initial 30", got)
	}
	// Who is offered the fields: the same callers as data.edits.
	outsider := e.principal("zed", "simulator")
	for _, tc := range []struct {
		who, tok string
		want     int
		offered  bool
	}{
		{"tenant token", e.tokenA, 200, true},
		{"opener author", e.alice, 200, true},
		{"second author", e.bob, 200, true},
		{"publisher", e.pat, 200, false},
		{"outsider", outsider, 403, false},
	} {
		var got diagram.BlueprintEnvelope
		code := e.call(tc.tok, "GET", path, nil, &got)
		if code != tc.want || (code == 200 && (len(fieldsOf(got.Blueprint)) == 1) != tc.offered) {
			t.Errorf("%s: %d, fields %q, want %d offered=%v", tc.who, code, fieldsOf(got.Blueprint), tc.want, tc.offered)
		}
		if code == 200 && got.Meta.CodeHash != out.Edit.CodeHash {
			t.Errorf("%s: hash %q", tc.who, got.Meta.CodeHash)
		}
	}
	var bad map[string]string
	if code := e.call(e.alice, "GET", "/v1/authoring/cases/"+out.Case.ID+"/diagram?format=svg", nil, &bad); code != http.StatusBadRequest {
		t.Errorf("format=svg = %d", code)
	}
	if code := e.call("", "GET", path, nil, nil); code != http.StatusUnauthorized {
		t.Errorf("no token = %d", code)
	}
	// The Mermaid text is not served here, and the answer says where it is.
	var mm map[string]string
	if code := e.call(e.alice, "GET", "/v1/authoring/cases/"+out.Case.ID+"/diagram?format=mermaid", nil, &mm); code != http.StatusBadRequest || !strings.Contains(mm["error"], "/v1/workflows/{id}/diagram?format=mermaid") {
		t.Errorf("format=mermaid = %d %v", code, mm)
	}
	// The flowjson default is unchanged by the format parameter.
	var env diagram.Envelope
	if code := e.call(e.alice, "GET", "/v1/authoring/cases/"+out.Case.ID+"/diagram?format=flowjson", nil, &env); code != 200 || !hasEdits(env) {
		t.Errorf("flowjson = %d", code)
	}
	// A closed case offers nothing to anyone who may read it.
	if code := e.call(e.alice, "POST", "/v1/authoring/cases/"+out.Case.ID+"/close", nil, nil); code != 200 {
		t.Fatalf("close = %d", code)
	}
	for who, tok := range map[string]string{"tenant token": e.tokenA, "opener": e.alice, "second author": e.bob, "publisher": e.pat} {
		var got diagram.BlueprintEnvelope
		if code := e.call(tok, "GET", path, nil, &got); code != 200 || len(fieldsOf(got.Blueprint)) != 0 {
			t.Errorf("closed, %s: %d, fields %q", who, code, fieldsOf(got.Blueprint))
		}
	}
}
