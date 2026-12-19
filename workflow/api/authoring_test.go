package api_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow"
)

const authBaseCode = `const k = agent("klassifizieren", { n: input.n });
stage("a");
if (when("groß", k.n > 20)) return { s: "gross" };
stage("b");
return { s: "klein" };
`

const authDraftCode = `const k = agent("klassifizieren", { n: input.n });
stage("a");
if (when("groß", k.n > 10)) return { s: "gross" };
stage("b");
return { s: "klein" };
`

func scYAML(name string, n int, want string, criteria ...string) string {
	y := fmt.Sprintf("name: %s\nworkflow: wf\ninput: { n: %d }\nagents:\n  klassifizieren: { returns: { n: %d } }\nexpect:\n  status: completed\n  output: { s: %s }\n", name, n, n, want)
	if len(criteria) > 0 {
		y += "criteria: [" + strings.Join(criteria, ", ") + "]\n"
	}
	return y
}

func scObj(name string, n int, want string, criteria ...string) map[string]any {
	return map[string]any{"name": name, "workflow": "wf", "input": map[string]any{"n": n},
		"agents": map[string]any{"klassifizieren": map[string]any{"returns": map[string]any{"n": n}}},
		"expect": map[string]any{"status": "completed", "output": map[string]any{"s": want}}, "criteria": criteria}
}

type authCase struct {
	ID           string `json:"id"`
	DefinitionID string `json:"definition_id"`
	BaseVersion  int    `json:"base_version"`
	Status       string `json:"status"`
	CriteriaHash string `json:"criteria_hash"`
	OpenedBy     string `json:"opened_by"`
	ConfirmedBy  string `json:"confirmed_by"`
	Criteria     []struct {
		ID               string `json:"id"`
		AddedAfterFreeze bool   `json:"added_after_freeze"`
	} `json:"criteria"`
	Scenarios []struct {
		By string `json:"by"`
	} `json:"scenarios"`
}

type authProposal struct {
	ID               string `json:"id"`
	Status           string `json:"status"`
	Revision         int    `json:"revision"`
	ProposedBy       string `json:"proposed_by"`
	PublishedVersion int    `json:"published_version"`
	DecidedBy        string `json:"decided_by"`
	DeclineReason    string `json:"decline_reason"`
}

type authEnv struct {
	*env
	alice, bob, pat, pia string
}

// authoringEnv has the base workflow at version 1 and four principals: alice
// writes the code, bob the scenarios, pat and pia are people who decide.
func authoringEnv(t *testing.T) *authEnv {
	t.Helper()
	e := shadowEnv(t, true, func(o *workflow.Options) { o.Authoring = &workflow.Authoring{Packs: []string{"nopack"}} })
	schema := map[string]any{"type": "object", "required": []string{"n"}, "properties": map[string]any{"n": map[string]any{"type": "number"}}}
	if code := e.call(e.tokenA, "PUT", "/v1/definitions/klassifizieren", map[string]any{"model": "m", "output_schema": schema}, nil); code != http.StatusCreated {
		t.Fatalf("PUT agent = %d", code)
	}
	if code := e.call(e.tokenA, "PUT", "/v1/definitions/wf", map[string]any{"kind": "workflow", "code": authBaseCode, "agents": []string{"klassifizieren"}}, nil); code != http.StatusCreated {
		t.Fatalf("PUT wf = %d", code)
	}
	return &authEnv{env: e,
		alice: e.principal("alice", "author", "simulator"), bob: e.principal("bob", "author", "simulator"),
		pat: e.principal("pat", "publisher"), pia: e.principal("pia", "publisher")}
}

func (e *authEnv) openCase(tok string) authCase {
	e.t.Helper()
	var c authCase
	body := map[string]any{"definition_id": "wf", "intent": "Invoices above 10 are large",
		"criteria":  []string{"large above 10", "boundary at 10"},
		"interface": map[string]any{"agents": []string{"klassifizieren"}, "stages": []string{"a", "b"}}}
	if code := e.call(tok, "POST", "/v1/authoring/cases", body, &c); code != http.StatusCreated {
		e.t.Fatalf("open case = %d", code)
	}
	return c
}

func (e *authEnv) confirmedCase() authCase {
	e.t.Helper()
	c := e.openCase(e.alice)
	if code := e.call(e.pat, "POST", "/v1/authoring/cases/"+c.ID+"/criteria/confirm", map[string]any{"hash": c.CriteriaHash}, &c); code != 200 {
		e.t.Fatalf("confirm = %d", code)
	}
	return c
}

func (e *authEnv) scenarios(c authCase, extra ...string) {
	e.t.Helper()
	var out authCase
	if code := e.call(e.bob, "POST", "/v1/authoring/cases/"+c.ID+"/scenarios", map[string]any{"scenario_yaml": scYAML("gross", 11, "gross", "K1")}, &out); code != 201 {
		e.t.Fatalf("scenario yaml = %d", code)
	}
	list := map[string]any{"scenarios": []any{scObj("grenze", 10, "klein", "K2"), scObj("klein", 5, "klein", extra...)}}
	if code := e.call(e.bob, "POST", "/v1/authoring/cases/"+c.ID+"/scenarios", list, &out); code != 201 || len(out.Scenarios) != 3 {
		e.t.Fatalf("scenario list = %d %+v", code, out)
	}
}

func (e *authEnv) proposal(c authCase, code string) authProposal {
	e.t.Helper()
	var p authProposal
	draft := map[string]any{"kind": "workflow", "code": code, "agents": []string{"klassifizieren"}}
	if st := e.call(e.alice, "POST", "/v1/authoring/cases/"+c.ID+"/proposals", map[string]any{"draft": draft}, &p); st != 201 {
		e.t.Fatalf("propose = %d", st)
	}
	return p
}

func (e *authEnv) waitChecked(id string) authProposal {
	e.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		var rv struct {
			Proposal authProposal `json:"proposal"`
		}
		if code := e.call(e.pat, "GET", "/v1/proposals/"+id, nil, &rv); code != 200 {
			e.t.Fatalf("GET proposal = %d", code)
		}
		if rv.Proposal.Status != "checking" {
			return rv.Proposal
		}
		if time.Now().After(deadline) {
			e.t.Fatal("the check never finished")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestAuthoringOverHTTP(t *testing.T) {
	e := authoringEnv(t)

	// Open, and a retried open is the same case.
	var c authCase
	body := map[string]any{"definition_id": "wf", "intent": "Invoices above 10 are large",
		"criteria": []string{"large above 10", "boundary at 10"}}
	if code := e.call(e.alice, "POST", "/v1/authoring/cases", body, &c, "Idempotency-Key", "open-1"); code != 201 {
		t.Fatalf("open = %d", code)
	}
	if c.Status != "criteria" || c.BaseVersion != 1 || c.OpenedBy != "alice" || len(c.Criteria) != 2 || c.Criteria[0].ID != "K1" || c.CriteriaHash == "" {
		t.Fatalf("case shape = %+v", c)
	}
	var again authCase
	if code := e.call(e.alice, "POST", "/v1/authoring/cases", body, &again, "Idempotency-Key", "open-1"); code != 201 || again.ID != c.ID {
		t.Fatalf("retried open = %d, %s want %s", code, again.ID, c.ID)
	}

	// Revise replaces, a retried add adds once, the hash follows.
	var revised authCase
	if code := e.call(e.alice, "PUT", "/v1/authoring/cases/"+c.ID+"/criteria", map[string]any{"criteria": []string{"large above 10", "boundary at 10", "small below"}}, &revised); code != 200 || len(revised.Criteria) != 3 || revised.CriteriaHash == c.CriteriaHash {
		t.Fatalf("revise = %d %+v", code, revised)
	}
	var added authCase
	for i := 0; i < 2; i++ {
		if code := e.call(e.alice, "POST", "/v1/authoring/cases/"+c.ID+"/criteria", map[string]any{"criteria": []string{"fourth"}}, &added, "Idempotency-Key", "add-1"); code != 201 {
			t.Fatalf("add #%d = %d", i, code)
		}
	}
	if len(added.Criteria) != 4 {
		t.Fatalf("a retried add added twice: %+v", added.Criteria)
	}

	// Before the confirmation: no scenarios, no proposals (409), no confirm of a stale hash.
	if code := e.call(e.bob, "POST", "/v1/authoring/cases/"+c.ID+"/scenarios", map[string]any{"scenario_yaml": scYAML("x", 1, "klein")}, nil); code != 409 {
		t.Errorf("scenarios before confirm = %d, want 409", code)
	}
	if code := e.call(e.pat, "POST", "/v1/authoring/cases/"+c.ID+"/criteria/confirm", map[string]any{"hash": c.CriteriaHash}, nil); code != 409 {
		t.Errorf("confirm of a stale hash = %d, want 409", code)
	}
	var confirmed authCase
	if code := e.call(e.pat, "POST", "/v1/authoring/cases/"+c.ID+"/criteria/confirm", map[string]any{"hash": added.CriteriaHash}, &confirmed); code != 200 ||
		confirmed.Status != "confirmed" || confirmed.ConfirmedBy != "pat" {
		t.Fatalf("confirm = %d %+v", code, confirmed)
	}
	// A criterion after the freeze is marked, not blocked.
	var late authCase
	if code := e.call(e.alice, "POST", "/v1/authoring/cases/"+c.ID+"/criteria", map[string]any{"criteria": []string{"late"}}, &late); code != 201 || !late.Criteria[4].AddedAfterFreeze {
		t.Fatalf("add after freeze = %d %+v", code, late.Criteria)
	}

	// Scenarios as YAML and as a JSON list; both by bob.
	e.scenarios(c, "K3", "K4", "K5")
	var read authCase
	if code := e.call(e.pat, "GET", "/v1/authoring/cases/"+c.ID, nil, &read); code != 200 || len(read.Scenarios) != 3 || read.Scenarios[0].By != "bob" {
		t.Fatalf("GET case = %d %+v", code, read)
	}
	var list struct {
		Cases []authCase `json:"cases"`
	}
	if code := e.call(e.alice, "GET", "/v1/authoring/cases?status=confirmed", nil, &list); code != 200 || len(list.Cases) != 1 {
		t.Fatalf("list = %d %+v", code, list)
	}
	if code := e.call(e.alice, "GET", "/v1/authoring/cases?status=closed", nil, &list); code != 200 || list.Cases == nil || len(list.Cases) != 0 {
		t.Fatalf("empty list = %d %+v: want [] and not null", code, list)
	}

	// No proposal yet is an empty list, not null; a token without author or
	// publisher may not list them.
	var none struct {
		Proposals []authProposal `json:"proposals"`
	}
	if code := e.call(e.pat, "GET", "/v1/authoring/cases/"+c.ID+"/proposals", nil, &none); code != 200 || none.Proposals == nil || len(none.Proposals) != 0 {
		t.Fatalf("list before any proposal = %d %+v: want []", code, none)
	}
	if code := e.call(e.principal("fin", "finance"), "GET", "/v1/authoring/cases/"+c.ID+"/proposals", nil, nil); code != 403 {
		t.Errorf("finance listing proposals = %d, want 403", code)
	}

	// The second writer rule shows as 403 for the scenario writer.
	draft := map[string]any{"kind": "workflow", "code": authDraftCode, "agents": []string{"klassifizieren"}}
	if code := e.call(e.bob, "POST", "/v1/authoring/cases/"+c.ID+"/proposals", map[string]any{"draft": draft}, nil); code != 403 {
		t.Errorf("the scenario writer proposes = %d, want 403", code)
	}
	var p authProposal
	if code := e.call(e.alice, "POST", "/v1/authoring/cases/"+c.ID+"/proposals", map[string]any{"draft": draft}, &p, "Idempotency-Key", "prop-1"); code != 201 || p.Revision != 1 || p.ProposedBy != "alice" {
		t.Fatalf("propose = %d %+v", code, p)
	}
	var p2 authProposal
	if code := e.call(e.alice, "POST", "/v1/authoring/cases/"+c.ID+"/proposals", map[string]any{"draft": draft}, &p2, "Idempotency-Key", "prop-1"); code != 201 || p2.ID != p.ID {
		t.Fatalf("retried propose = %d, %s want %s", code, p2.ID, p.ID)
	}
	if got := e.waitChecked(p.ID); got.Status != "ready" {
		t.Fatalf("proposal is %s", got.Status)
	}

	// The case's proposals, for the browser editor (ADR-0039).
	var props struct {
		Proposals []authProposal `json:"proposals"`
	}
	if code := e.call(e.pat, "GET", "/v1/authoring/cases/"+c.ID+"/proposals", nil, &props); code != 200 ||
		len(props.Proposals) != 1 || props.Proposals[0].ID != p.ID || props.Proposals[0].ProposedBy != "alice" {
		t.Fatalf("list proposals = %d %+v", code, props)
	}
	if code := e.call(e.tokenB, "GET", "/v1/authoring/cases/"+c.ID+"/proposals", nil, nil); code != 404 {
		t.Errorf("tenant B listing tenant A's proposals = %d, want 404", code)
	}

	// The Vorlage.
	var rv map[string]any
	if code := e.call(e.pat, "GET", "/v1/proposals/"+p.ID, nil, &rv); code != 200 {
		t.Fatalf("review = %d", code)
	}
	for _, k := range []string{"proposal", "case", "timeline", "criteria", "stories", "blockers", "diff", "fields", "widened", "diagram", "changes", "coverage", "obligations", "mutants", "live_instances"} {
		if _, ok := rv[k]; !ok {
			t.Errorf("review has no %q", k)
		}
	}
	for _, k := range []string{"blockers", "widened", "stories", "timeline"} {
		if rv[k] == nil {
			t.Errorf("review %q is null; want a list", k)
		}
	}
	if strings.Contains(fmt.Sprint(rv["case"]), "klassifizieren\", {") {
		t.Errorf("the review's case shows code")
	}
	req, _ := http.NewRequest("GET", e.srv.URL+"/v1/proposals/"+p.ID+"?format=mermaid", nil)
	req.Header.Set("Authorization", "Bearer "+e.pat)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	buf := make([]byte, 4096)
	for n, _ := resp.Body.Read(buf); n > 0; n, _ = resp.Body.Read(buf) {
		sb.Write(buf[:n])
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") || !strings.Contains(sb.String(), "flowchart") {
		t.Errorf("mermaid = %d %q %.60q", resp.StatusCode, resp.Header.Get("Content-Type"), sb.String())
	}
	if code := e.call(e.pat, "GET", "/v1/proposals/"+p.ID+"?format=svg", nil, nil); code != 400 {
		t.Errorf("format=svg = %d, want 400", code)
	}

	// Publish: a person other than the author, a new version, the case closes.
	var pub authProposal
	if code := e.call(e.pia, "POST", "/v1/proposals/"+p.ID+"/publish", nil, &pub); code != 200 || pub.Status != "published" || pub.PublishedVersion != 2 || pub.DecidedBy != "pia" {
		t.Fatalf("publish = %d %+v", code, pub)
	}
	var def struct {
		Version int `json:"version"`
	}
	if code := e.call(e.tokenA, "GET", "/v1/definitions/wf", nil, &def); code != 200 || def.Version != 2 {
		t.Fatalf("definition = %d %+v", code, def)
	}
	if code := e.call(e.pia, "POST", "/v1/proposals/"+p.ID+"/publish", nil, nil); code != 409 {
		t.Errorf("second publish = %d, want 409", code)
	}
	var closed authCase
	if code := e.call(e.pat, "GET", "/v1/authoring/cases/"+c.ID, nil, &closed); code != 200 || closed.Status != "closed" {
		t.Errorf("case after publish = %d %+v", code, closed)
	}
	if code := e.call(e.alice, "POST", "/v1/authoring/cases/"+c.ID+"/close", nil, &closed); code != 200 || closed.Status != "closed" {
		t.Errorf("close of a closed case = %d", code)
	}
}

func TestAuthoringDeclineAndStatuses(t *testing.T) {
	e := authoringEnv(t)
	c := e.confirmedCase()
	e.scenarios(c)
	p := e.proposal(c, authDraftCode)
	if got := e.waitChecked(p.ID); got.Status != "ready" {
		t.Fatalf("proposal is %s", got.Status)
	}
	pid := "/v1/proposals/" + p.ID
	cid := "/v1/authoring/cases/" + c.ID
	const ghost = "00000000-0000-4000-8000-000000000001"

	var dec authProposal
	if code := e.call(e.pat, "POST", pid+"/decline", map[string]any{"reason": ""}, nil); code != 400 {
		t.Errorf("decline without a reason = %d, want 400", code)
	}
	if code := e.call(e.pat, "POST", pid+"/decline", map[string]any{"reason": "too early"}, &dec); code != 200 || dec.Status != "declined" || dec.DeclineReason != "too early" {
		t.Fatalf("decline = %d %+v", code, dec)
	}
	if code := e.call(e.pat, "POST", pid+"/decline", map[string]any{"reason": "again"}, nil); code != 409 {
		t.Errorf("decline of a declined proposal = %d, want 409", code)
	}
	if code := e.call(e.pat, "POST", pid+"/publish", nil, nil); code != 409 {
		t.Errorf("publish of a declined proposal = %d, want 409", code)
	}

	// Every route: 400 for a bad body, 404 for an id that is not the tenant's
	// (or not an id), 403 for a token without the role, 401 without a token.
	for _, tc := range []struct {
		name, tok, method, path string
		body                    any
		want                    int
	}{
		{"open without intent", e.alice, "POST", "/v1/authoring/cases", map[string]any{"definition_id": "wf", "criteria": []string{"a"}}, 400},
		{"open with a typo field", e.alice, "POST", "/v1/authoring/cases", map[string]any{"definition_id": "wf", "intnt": "x"}, 400},
		{"revise unknown case", e.alice, "PUT", "/v1/authoring/cases/" + ghost + "/criteria", map[string]any{"criteria": []string{"a"}}, 404},
		{"revise after confirm", e.alice, "PUT", cid + "/criteria", map[string]any{"criteria": []string{"a"}}, 409},
		{"add nothing", e.alice, "POST", cid + "/criteria", map[string]any{"criteria": []string{}}, 400},
		{"add to a not-uuid", e.alice, "POST", "/v1/authoring/cases/nope/criteria", map[string]any{"criteria": []string{"a"}}, 404},
		{"confirm without hash", e.pat, "POST", cid + "/criteria/confirm", map[string]any{}, 400},
		{"confirm unknown", e.pat, "POST", "/v1/authoring/cases/" + ghost + "/criteria/confirm", map[string]any{"hash": "x"}, 404},
		{"confirm a hash that is not current", e.pat, "POST", cid + "/criteria/confirm", map[string]any{"hash": "0000"}, 409},
		{"scenarios both forms", e.bob, "POST", cid + "/scenarios", map[string]any{"scenario_yaml": scYAML("z", 1, "klein"), "scenarios": []any{scObj("y", 1, "klein")}}, 400},
		{"scenarios none", e.bob, "POST", cid + "/scenarios", map[string]any{}, 400},
		{"scenarios broken yaml", e.bob, "POST", cid + "/scenarios", map[string]any{"scenario_yaml": "name: [x"}, 400},
		{"scenarios duplicate name", e.bob, "POST", cid + "/scenarios", map[string]any{"scenario_yaml": scYAML("gross", 11, "gross")}, 400},
		{"scenarios unknown case", e.bob, "POST", "/v1/authoring/cases/" + ghost + "/scenarios", map[string]any{"scenario_yaml": scYAML("q", 1, "klein")}, 404},
		{"propose no draft", e.alice, "POST", cid + "/proposals", map[string]any{}, 400},
		{"propose unknown case", e.alice, "POST", "/v1/authoring/cases/" + ghost + "/proposals", map[string]any{"draft": map[string]any{"kind": "workflow", "code": "return 1;"}}, 404},
		{"proposal unknown", e.pat, "GET", "/v1/proposals/" + ghost, nil, 404},
		{"proposal not an id", e.pat, "GET", "/v1/proposals/nope", nil, 404},
		{"publish unknown", e.pat, "POST", "/v1/proposals/" + ghost + "/publish", nil, 404},
		{"decline unknown", e.pat, "POST", "/v1/proposals/" + ghost + "/decline", map[string]any{"reason": "x"}, 404},
		{"close unknown", e.pat, "POST", "/v1/authoring/cases/" + ghost + "/close", nil, 404},
		{"get unknown case", e.alice, "GET", "/v1/authoring/cases/" + ghost, nil, 404},
		{"proposals of an unknown case", e.pat, "GET", "/v1/authoring/cases/" + ghost + "/proposals", nil, 404},
		{"proposals of a not-uuid", e.pat, "GET", "/v1/authoring/cases/nope/proposals", nil, 404},
		{"no token", "", "GET", cid, nil, 401},
	} {
		if got := e.call(tc.tok, tc.method, tc.path, tc.body, nil); got != tc.want {
			t.Errorf("%s: %s %s = %d, want %d", tc.name, tc.method, tc.path, got, tc.want)
		}
	}
	// The tenant's token is tenant B's admin here: it has no author role but is
	// admin, so another tenant's case is a 404, not a 403.
	if got := e.call(e.tokenB, "GET", cid, nil, nil); got != 404 {
		t.Errorf("tenant B reading tenant A's case = %d, want 404", got)
	}
}

// A principal with simulator and author is the assistant's token. It may write
// a case, and it may not decide, nor read what production reports hold.
func TestAuthoringPrincipalCannotDecideOrReadShadow(t *testing.T) {
	e := authoringEnv(t)
	c := e.confirmedCase()
	e.scenarios(c)
	p := e.proposal(c, authDraftCode)
	if got := e.waitChecked(p.ID); got.Status != "ready" {
		t.Fatalf("proposal is %s", got.Status)
	}
	assistant := e.alice // {author, simulator}

	var posted shadowView
	if code := e.call(e.tokenA, "POST", "/v1/shadow-runs", map[string]any{"scenario_yaml": shadowYAML}, &posted); code != 202 {
		t.Fatalf("shadow POST = %d", code)
	}
	e.call(e.tokenA, "GET", "/v1/shadow-runs/"+posted.ID+"?wait=20s", nil, &posted)

	// Each body is valid for its route, so a refusal is the guard's or the
	// engine's and never the handler's own validation.
	for _, rt := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/v1/proposals/" + p.ID + "/publish", nil},
		{"POST", "/v1/proposals/" + p.ID + "/decline", map[string]any{"reason": "x"}},
		{"POST", "/v1/authoring/cases/" + c.ID + "/criteria/confirm", map[string]any{"hash": c.CriteriaHash}},
		{"POST", "/v1/shadow-runs", map[string]any{"scenario_yaml": shadowYAML}}, {"GET", "/v1/shadow-runs", nil},
		{"GET", "/v1/shadow-runs/" + posted.ID, nil}, {"DELETE", "/v1/shadow-runs/" + posted.ID, nil},
	} {
		if code := e.call(assistant, rt.method, rt.path, rt.body, nil); code != 403 {
			t.Errorf("author+simulator: %s %s = %d, want 403", rt.method, rt.path, code)
		}
	}
	// A shadow report is not reachable as a simulation either.
	if code := e.call(assistant, "GET", "/v1/simulations/"+posted.ID, nil, nil); code != 404 {
		t.Errorf("shadow id via /v1/simulations/{id} = %d, want 404", code)
	}
	// An author may not read production runs through the coverage route.
	if code := e.call(assistant, "GET", "/v1/simulations/"+posted.ID+"/coverage", nil, nil); code != 404 {
		t.Errorf("shadow id via coverage = %d, want 404", code)
	}
	// A publisher alone does not write.
	one := map[string]any{"criteria": []string{"a"}}
	for _, rt := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/v1/authoring/cases", map[string]any{"definition_id": "wf", "intent": "x", "criteria": []string{"a"}}},
		{"POST", "/v1/authoring/cases/" + c.ID + "/criteria", one},
		{"PUT", "/v1/authoring/cases/" + c.ID + "/criteria", one},
		{"POST", "/v1/authoring/cases/" + c.ID + "/scenarios", map[string]any{"scenario_yaml": scYAML("zz", 1, "klein")}},
		{"POST", "/v1/authoring/cases/" + c.ID + "/proposals", map[string]any{"draft": map[string]any{"kind": "workflow", "code": "return 1;"}}},
	} {
		if code := e.call(e.pat, rt.method, rt.path, rt.body, nil); code != 403 {
			t.Errorf("publisher: %s %s = %d, want 403", rt.method, rt.path, code)
		}
	}
	// A principal with neither role reads nothing of authoring.
	sim := e.principal("sim", "simulator")
	for _, rt := range []struct{ method, path string }{
		{"GET", "/v1/authoring/cases"}, {"GET", "/v1/authoring/cases/" + c.ID}, {"GET", "/v1/proposals/" + p.ID},
		{"POST", "/v1/authoring/cases/" + c.ID + "/close"},
	} {
		if code := e.call(sim, rt.method, rt.path, nil, nil); code != 403 {
			t.Errorf("simulator: %s %s = %d, want 403", rt.method, rt.path, code)
		}
	}
}

// The routes are not where the rule lives. The same actors, calling the engine
// directly the way the in-process assistant does, get the same refusals, so
// removing a route guard would not open anything.
func TestAuthoringEngineRefusesWhatTheGuardsRefuse(t *testing.T) {
	e := authoringEnv(t)
	c := e.confirmedCase()
	e.scenarios(c)
	p := e.proposal(c, authDraftCode)
	if got := e.waitChecked(p.ID); got.Status != "ready" {
		t.Fatalf("proposal is %s", got.Status)
	}
	ctx, tid := context.Background(), e.tenA.ID
	assistant := workflow.Actor{Name: "agent:x", Roles: []string{"author", "simulator"}}
	mixed := workflow.Actor{Name: "mixed", Roles: []string{"author", "publisher"}}
	publisher := workflow.Actor{Name: "pat", Roles: []string{"publisher"}}
	sim := workflow.Actor{Name: "sim", Roles: []string{"simulator"}}

	checks := map[string]error{}
	_, checks["confirm by author"] = e.eng.ConfirmCriteria(ctx, tid, assistant, c.ID, c.CriteriaHash)
	_, checks["confirm by author+publisher"] = e.eng.ConfirmCriteria(ctx, tid, mixed, c.ID, c.CriteriaHash)
	_, checks["publish by author"] = e.eng.PublishProposal(ctx, tid, assistant, p.ID)
	_, checks["publish by author+publisher"] = e.eng.PublishProposal(ctx, tid, mixed, p.ID)
	_, checks["decline by author+publisher"] = e.eng.DeclineProposal(ctx, tid, mixed, p.ID, "x")
	_, checks["decline by author"] = e.eng.DeclineProposal(ctx, tid, assistant, p.ID, "x")
	_, checks["open by publisher"] = e.eng.OpenCase(ctx, tid, publisher, workflow.OpenCaseSpec{DefinitionID: "wf", Intent: "x", Criteria: []string{"a"}})
	_, checks["add by publisher"] = e.eng.AddCriteria(ctx, tid, publisher, c.ID, []string{"a"}, "")
	_, checks["propose by publisher"] = e.eng.Propose(ctx, tid, publisher, c.ID, []byte(`{"kind":"workflow","code":"return 1;"}`), "")
	_, checks["read case by simulator"] = e.eng.Case(ctx, tid, sim, c.ID)
	_, checks["review by simulator"] = e.eng.Review(ctx, tid, sim, p.ID)
	_, checks["close by simulator"] = e.eng.CloseCase(ctx, tid, sim, c.ID)
	_, checks["shadow run read by author"] = e.eng.ShadowRun(ctx, tid, assistant, "00000000-0000-4000-8000-000000000001")
	for name, err := range checks {
		if !errors.Is(err, workflow.ErrForbidden) {
			t.Errorf("%s: %v, want ErrForbidden", name, err)
		}
	}
}

func TestAuthoringIdempotencyKeys(t *testing.T) {
	e := authoringEnv(t)
	c := e.openCase(e.alice)
	cid := "/v1/authoring/cases/" + c.ID

	// The assistant's own key space is not for HTTP clients.
	for _, tc := range []struct{ method, path string }{
		{"POST", "/v1/authoring/cases"}, {"PUT", cid + "/criteria"}, {"POST", cid + "/criteria"},
		{"POST", cid + "/scenarios"}, {"POST", cid + "/proposals"},
	} {
		if code := e.call(e.alice, tc.method, tc.path, map[string]any{}, nil, "Idempotency-Key", "agent:1:2"); code != 400 {
			t.Errorf("%s %s with an agent: key = %d, want 400", tc.method, tc.path, code)
		}
	}

	// A key is one request: another kind of write or another body is a 409.
	add := func(key string, texts ...string) int {
		return e.call(e.alice, "POST", cid+"/criteria", map[string]any{"criteria": texts}, nil, "Idempotency-Key", key)
	}
	if code := add("k1", "first"); code != 201 {
		t.Fatalf("add = %d", code)
	}
	if code := add("k1", "first"); code != 201 {
		t.Errorf("retry = %d, want 201", code)
	}
	if code := add("k1", "something else"); code != 409 {
		t.Errorf("same key, other body = %d, want 409", code)
	}
	if code := e.call(e.alice, "PUT", cid+"/criteria", map[string]any{"criteria": []string{"first"}}, nil, "Idempotency-Key", "k1"); code != 409 {
		t.Errorf("same key, other kind = %d, want 409", code)
	}
	open := map[string]any{"definition_id": "wf", "intent": "one", "criteria": []string{"a"}}
	if code := e.call(e.alice, "POST", "/v1/authoring/cases", open, nil, "Idempotency-Key", "o1"); code != 201 {
		t.Fatalf("open = %d", code)
	}
	open["intent"] = "two"
	if code := e.call(e.alice, "POST", "/v1/authoring/cases", open, nil, "Idempotency-Key", "o1"); code != 409 {
		t.Errorf("open again with another intent = %d, want 409", code)
	}
}

func TestAuthoringProposalErrorsMapToStatuses(t *testing.T) {
	e := authoringEnv(t)
	c := e.confirmedCase()
	e.scenarios(c)
	draft := map[string]any{"kind": "workflow", "code": authDraftCode, "agents": []string{"klassifizieren"}, "packs": []string{"nopack"}}
	if code := e.call(e.alice, "POST", "/v1/authoring/cases/"+c.ID+"/proposals", map[string]any{"draft": draft}, nil); code != 400 {
		t.Errorf("a pack the host does not have = %d, want 400", code)
	}
	// The 403 names every role that would have passed.
	var msg struct {
		Error string `json:"error"`
	}
	if code := e.call(e.pat, "GET", "/v1/shadow-runs", nil, nil); code != 403 {
		t.Fatalf("publisher on shadow = %d", code)
	}
	sim := e.principal("sim", "simulator")
	if code := e.call(sim, "GET", "/v1/authoring/cases", nil, &msg); code != 403 || !strings.Contains(msg.Error, "author or publisher") {
		t.Errorf("reader guard = %d %q", code, msg.Error)
	}
}
