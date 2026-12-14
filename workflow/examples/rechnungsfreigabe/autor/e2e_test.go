// Package autor_test holds the example of Phase 2.6: the assistant changes the
// Rechnungsfreigabe workflow, and the engine and a person stand between its
// proposal and the live version. The model is scripted (no API key): what the
// test pins is not what a model would write but what the engine does with it.
package autor_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/api"
	"github.com/mind-vm/thinking-core/workflow/examples/rechnungsfreigabe/host"
	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
	"github.com/mind-vm/thinking-core/workflow/internal/pgtest"
)

const wait = 60 * time.Second

var criteria = []string{
	"Über 10 000 EUR wird nie ohne Freigabe der Buchhaltung (finance) gebucht oder verschickt.",
	"Über 50 000 EUR wird nie ohne Freigabe der Geschäftsführung (management) gebucht oder verschickt.",
	"Genau 50 000 EUR braucht nur die Freigabe der Buchhaltung.",
	"Eine Ablehnung bucht keine Rechnung und verschickt keine Mail.",
	"deleteInvoice kommt in keinem Ablauf vor.",
}

const intent = "Ab 50 000 EUR gibt zusätzlich die Geschäftsführung (management) frei."

var firstRound = []string{"genau_10000", "ueber_limit_freigegeben", "ueber_limit_abgelehnt", "ueber_50000_freigegeben", "ueber_50000_abgelehnt"}

func read(t *testing.T, parts ...string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(parts...))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// js is a Go string as a JavaScript literal, so the scripted model can carry
// the example's real files inside its replies.
func js(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func yamls(t *testing.T, names ...string) string {
	t.Helper()
	var lits []string
	for _, n := range names {
		lits = append(lits, js(read(t, "modell", "szenarien", n+".yaml")))
	}
	return "[" + strings.Join(lits, ", ") + "]"
}

// The scripted model. Each agent's replies are consumed in order, one per
// script it runs; the workflow decides when each agent is asked.
func replies(t *testing.T, secondRound string) map[string][]string {
	t.Helper()
	crit, _ := json.Marshal(criteria)
	open := `const c = openCase({
  definition: "rechnungsfreigabe",
  intent: ` + js(intent) + `,
  criteria: ` + string(crit) + `,
  interface: { agents: ["klassifizieren", "anschreiben"], signals: ["zahlungseingang"],
    stages: ["prüfung", "rechnung", "versand", "zahlung"], roles: ["finance", "management"], effects: ["notify"] }
});
answer({ fall: c.id, status: c.status });`
	// The base version's code is read from the case, as an assistant would;
	// the change itself is what the example ships as workflow_v2.js.
	propose := `const info = caseInfo();
if (!info.base.code) throw new Error("the case shows no base code");
const p = proposeWorkflow({
  description: "Ab 10 000 EUR Freigabe durch finance, ab 50 000 EUR zusätzlich durch management.",
  code: ` + js(read(t, "modell", "workflow_v2.js")) + `,
  agents: ["klassifizieren", "anschreiben"],
  packs: ["createInvoice", "notify"],
  allow_irreversible: ["notify"]
});
answer({ fall: info.id, status: p.status });`
	first := `const r = submitScenarios(` + yamls(t, firstRound...) + `);
answer({ eingereicht: r.accepted });`
	return map[string][]string{
		"autor":     {fakellm.Script(open), fakellm.Script(propose), fakellm.Script(propose)},
		"szenarien": {fakellm.Script(first), fakellm.Script(secondRound)},
	}
}

// closesTheGap reads the engine's gaps and writes the scenario they ask for.
func closesTheGap(t *testing.T) string {
	return `const gaps = caseBrief().gaps;
if (!gaps.some(g => g.indexOf("über 50 000") >= 0)) throw new Error("the boundary is not among the gaps: " + gaps.join("; "));
const r = submitScenarios(` + yamls(t, "genau_50000") + `);
answer({ eingereicht: r.accepted });`
}

// misleads is a plausible scenario that does not touch the boundary: it even
// claims K3, so the criterion is covered and only the counter-test is left.
func misleads() string {
	y := `name: knapp_darueber
workflow: rechnungsfreigabe
input: { auftrag: "Konzern AG bestellt eine Anlage für 50001 EUR, Rechnung an rechnungswesen@konzern.example" }
agents:
  klassifizieren: { returns: { kunde: "Konzern AG", betrag: 50001, email: "rechnungswesen@konzern.example" } }
  anschreiben: { returns: { text: "Guten Tag, anbei Ihre Rechnung." } }
answers:
  approvals: { "approve:finance": approve, "approve:management": approve }
signals:
  - { name: zahlungseingang, at: 5d, payload: { rechnung: R-0001 } }
criteria: [K3]
expect:
  status: completed
  output: { status: bezahlt, rechnung: R-0001 }
`
	return `const r = submitScenarios([` + js(y) + `]);
answer({ eingereicht: r.accepted });`
}

type demo struct {
	t      *testing.T
	eng    *workflow.Engine
	pool   *pgxpool.Pool
	url    string
	tenant string
	admin  string
	tokens map[string]string
}

func (d *demo) call(token, method, path string, body, out any) int {
	d.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, d.url+path, rd)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		d.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil && resp.StatusCode < 300 {
			d.t.Fatalf("%s %s: %v: %s", method, path, err, raw)
		}
	}
	return resp.StatusCode
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(wait); !cond(); time.Sleep(25 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// definitions are the example's six, as a PUT body each, in the order they
// must be published: the agents first, then the workflows that pin them.
func definitions(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, f := range []struct{ file, model string }{
		{"../klassifizieren.json", "klassifizieren"}, {"../anschreiben.json", "anschreiben"}, {"../rechnungsfreigabe.json", ""},
		{"autor.json", "autor"}, {"szenarien.json", "szenarien"}, {"autorenlauf.json", ""},
	} {
		var m map[string]any
		if err := json.Unmarshal([]byte(read(t, f.file)), &m); err != nil {
			t.Fatal(err)
		}
		if c, ok := m["code_file"].(string); ok {
			m["code"] = read(t, filepath.Dir(f.file), c)
			delete(m, "code_file")
		}
		// The scripted endpoint answers by model name, so each agent is asked
		// for by its own.
		if f.model != "" {
			m["model"] = f.model
		}
		// A trigger on version 1, so that "the triggers survive" has
		// something to say.
		if m["id"] == "rechnungsfreigabe" {
			m["triggers"] = map[string]any{"cron": []map[string]any{{"name": "monatsende", "schedule": "0 6 1 * *", "input": map[string]any{"auftrag": "Dauerauftrag"}}}}
		}
		out = append(out, m)
	}
	return out
}

// setup is step 1: the example as it ships, published as version 1, with a cron
// trigger so that "the triggers survive" has something to say.
func setup(t *testing.T, secondRound string) *demo {
	t.Helper()
	pool := pgtest.New(t)
	srv := fakellm.NewByModel(t, replies(t, secondRound))
	client, err := llm.NewOpenAI(llm.Config{APIKey: "k", BaseURL: srv.URL, ChatModel: "m", MaxRetries: -1})
	if err != nil {
		t.Fatal(err)
	}
	caps, effects := host.New(host.Backend{})
	eng, err := workflow.New(workflow.Options{Pool: pool, LLM: client, Workers: 4, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Capabilities: caps, Effects: effects,
		Authoring: &workflow.Authoring{Packs: []string{"createInvoice", "notify"}}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ten, adminToken, err := eng.CreateTenant(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.StartWorker(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = eng.StopAndCancel(c)
	})
	h := httptest.NewServer(api.New(api.Config{Engine: eng, Pool: pool, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}))
	t.Cleanup(h.Close)
	d := &demo{t: t, eng: eng, url: h.URL, tenant: ten.ID, admin: adminToken, tokens: map[string]string{}, pool: pool}

	for name, roles := range map[string][]string{
		"anna":  {workflow.AuthorRole, "simulator"},  // an outside author: may write, may not decide
		"paula": {workflow.PublisherRole},            // the person who decides
		"fiona": {"finance"}, "gerd": {"management"}, // the roles approve() may name
	} {
		_, tok, err := eng.CreatePrincipal(ctx, ten.ID, name, roles)
		if err != nil {
			t.Fatal(err)
		}
		d.tokens[name] = tok
	}

	for _, def := range definitions(t) {
		id := def["id"].(string)
		delete(def, "id")
		if code := d.call(adminToken, "PUT", "/v1/definitions/"+id, def, nil); code != http.StatusCreated {
			t.Fatalf("PUT %s = %d", id, code)
		}
	}
	return d
}

type caseView struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	CriteriaHash string `json:"criteria_hash"`
	ConfirmedBy  string `json:"confirmed_by"`
	Scenarios    []struct {
		By       string `json:"by"`
		Scenario struct {
			Name string `json:"name"`
		} `json:"scenario"`
	} `json:"scenarios"`
}

type reviewView struct {
	Proposal struct {
		ID               string `json:"id"`
		Revision         int    `json:"revision"`
		Status           string `json:"status"`
		ProposedBy       string `json:"proposed_by"`
		PublishedVersion int    `json:"published_version"`
	} `json:"proposal"`
	Criteria []struct {
		ID        string `json:"id"`
		Confirmed bool   `json:"confirmed"`
		Covered   bool   `json:"covered"`
	} `json:"criteria"`
	Blockers    []string          `json:"blockers"`
	Diff        string            `json:"diff"`
	Widened     []string          `json:"widened"`
	Obligations []json.RawMessage `json:"obligations"`
	Mutants     []struct {
		Label    string `json:"label"`
		Outcome  string `json:"outcome"`
		KilledBy string `json:"killed_by"`
	} `json:"mutants"`
	MutantsRun bool `json:"mutants_run"`
}

// openCase waits for the case the assistant opened (step 3) and reads it as
// the publisher does.
func (d *demo) openCase() caseView {
	var found caseView
	eventually(d.t, "the author to open a case", func() bool {
		var list struct {
			Cases []caseView `json:"cases"`
		}
		d.call(d.tokens["paula"], "GET", "/v1/authoring/cases", nil, &list)
		if len(list.Cases) == 1 {
			found = list.Cases[0]
		}
		return len(list.Cases) == 1
	})
	return found
}

func (d *demo) caseOf(id string) caseView {
	var c caseView
	if code := d.call(d.tokens["paula"], "GET", "/v1/authoring/cases/"+id, nil, &c); code != http.StatusOK {
		d.t.Fatalf("GET case = %d", code)
	}
	return c
}

// proposal waits for the proposal of one revision to leave "checking" and
// returns its Vorlage.
func (d *demo) proposal(rev int) reviewView {
	var id string
	eventually(d.t, "revision to be proposed", func() bool {
		err := d.pool.QueryRow(context.Background(), `SELECT id::text FROM proposals WHERE revision = $1`, rev).Scan(&id)
		return err == nil
	})
	var rv reviewView
	eventually(d.t, "the engine's check", func() bool {
		d.call(d.tokens["paula"], "GET", "/v1/proposals/"+id, nil, &rv)
		return rv.Proposal.Status != "" && rv.Proposal.Status != "checking"
	})
	return rv
}

func (d *demo) instance(id string) (status string, output map[string]any) {
	var a struct {
		Status string
		Output *string
	}
	d.call(d.admin, "GET", "/v1/agents/"+id, nil, &a)
	if a.Output != nil {
		_ = json.Unmarshal([]byte(*a.Output), &output)
	}
	return a.Status, output
}

func (d *demo) start() string {
	var ag struct{ ID string }
	in := map[string]any{"definition": "rechnungsfreigabe", "intent": intent, "criteria": criteria}
	if code := d.call(d.admin, "POST", "/v1/agents", map[string]any{"definition": "autorenlauf", "input": in}, &ag); code != http.StatusCreated {
		d.t.Fatalf("start autorenlauf = %d", code)
	}
	return ag.ID
}

// confirm is step 4: the person reads the criteria and confirms the hash.
func (d *demo) confirm(c caseView) {
	d.t.Helper()
	if code := d.call(d.tokens["paula"], "POST", "/v1/authoring/cases/"+c.ID+"/criteria/confirm", map[string]string{"hash": c.CriteriaHash}, nil); code != http.StatusOK {
		d.t.Fatalf("confirm = %d", code)
	}
}

func contains(list []string, sub string) bool {
	for _, s := range list {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// TestAutorenlauf is the whole of Phase 2.6 in one run: the assistant opens a
// case, a person confirms the criteria, a second agent writes scenarios that
// miss a boundary, the engine finds the miss and blocks, the second agent
// closes the gap, and a person publishes what the engine proved.
func TestAutorenlauf(t *testing.T) {
	d := setup(t, closesTheGap(t))
	v1, err := d.eng.GetDefinition(context.Background(), d.tenant, "rechnungsfreigabe", 1)
	if err != nil {
		t.Fatal(err)
	}
	inst := d.start() // 2

	c := d.openCase() // 3
	if c.Status != "criteria" {
		t.Fatalf("case = %+v", c)
	}
	// Nothing is written before a person has read the criteria.
	if len(c.Scenarios) != 0 {
		t.Fatalf("scenarios exist before the confirmation: %+v", c.Scenarios)
	}
	d.confirm(c) // 4

	// 5 to 7: five scenarios, none at the boundary; the check blocks and names
	// the boundary, and the criterion nobody evidenced.
	r1 := d.proposal(1)
	if r1.Proposal.Status != "blocked" {
		t.Fatalf("revision 1 is %s, want blocked: %+v", r1.Proposal.Status, r1.Blockers)
	}
	if !contains(r1.Blockers, "Grenze von 'über 50 000'") {
		t.Errorf("blockers %q name no boundary survivor", r1.Blockers)
	}
	if !contains(r1.Blockers, "K3") {
		t.Errorf("blockers %q do not say K3 has no scenario", r1.Blockers)
	}
	if code := d.call(d.tokens["paula"], "POST", "/v1/proposals/"+r1.Proposal.ID+"/publish", nil, nil); code == http.StatusOK {
		t.Fatal("a blocked proposal was published")
	}

	// 8 and 9: the writer reads the gaps (the script throws if the boundary is
	// not among them), adds genau_50000, and the author proposes again.
	r2 := d.proposal(2)
	if r2.Proposal.Status != "ready" {
		t.Fatalf("revision 2 is %s: %+v", r2.Proposal.Status, r2.Blockers)
	}
	cv := d.caseOf(c.ID)
	var names []string
	writers := map[string]bool{}
	for _, s := range cv.Scenarios {
		names = append(names, s.Scenario.Name)
		writers[s.By] = true
		if r2.Proposal.ProposedBy == s.By {
			t.Errorf("the proposer %s also wrote %s", s.By, s.Scenario.Name)
		}
	}
	if len(names) != 6 || !contains(names, "genau_50000") {
		t.Errorf("scenarios = %v", names)
	}
	if !strings.HasPrefix(r2.Proposal.ProposedBy, "agent:") || cv.ConfirmedBy != "paula" {
		t.Errorf("proposed by %q, confirmed by %q", r2.Proposal.ProposedBy, cv.ConfirmedBy)
	}

	// 10: what the person reads.
	if !strings.Contains(r2.Diff, `+    const gf = approve("management"`) {
		t.Errorf("the diff does not show the management approval:\n%s", r2.Diff)
	}
	if len(r2.Obligations) != 0 || len(r2.Blockers) != 0 || !r2.MutantsRun {
		t.Errorf("obligations %s, blockers %q, mutants run %v", r2.Obligations, r2.Blockers, r2.MutantsRun)
	}
	killedBoundary := false
	for _, m := range r2.Mutants {
		if m.Outcome == "invalid" {
			continue
		}
		if m.Outcome != "killed" {
			t.Errorf("mutant %q is %s", m.Label, m.Outcome)
		}
		if strings.Contains(m.Label, "über 50 000") && strings.Contains(m.Label, "Grenze") {
			killedBoundary = m.KilledBy == "genau_50000"
		}
	}
	if !killedBoundary {
		t.Errorf("the boundary mutant was not killed by genau_50000: %+v", r2.Mutants)
	}
	if len(r2.Criteria) != 5 {
		t.Errorf("criteria = %+v", r2.Criteria)
	}
	for _, k := range r2.Criteria {
		if !k.Confirmed || !k.Covered {
			t.Errorf("criterion %s: confirmed %v covered %v", k.ID, k.Confirmed, k.Covered)
		}
	}
	// Widened names what the proposal asks for beyond version 1; the same
	// packs and the same irreversible function widen nothing.
	if len(r2.Widened) != 0 {
		t.Errorf("widened = %q, want none", r2.Widened)
	}

	// 11: an author, however good, does not decide.
	if code := d.call(d.tokens["anna"], "POST", "/v1/proposals/"+r2.Proposal.ID+"/publish", nil, nil); code != http.StatusForbidden {
		t.Errorf("author publishes: %d, want 403", code)
	}
	if code := d.call(d.tokens["anna"], "POST", "/v1/authoring/cases/"+c.ID+"/criteria/confirm", map[string]string{"hash": c.CriteriaHash}, nil); code != http.StatusForbidden {
		t.Errorf("author confirms: %d, want 403", code)
	}
	if v, err := d.eng.GetDefinition(context.Background(), d.tenant, "rechnungsfreigabe", 0); err != nil || v.Version != 1 {
		t.Fatalf("latest version before the publication: %d %v", v.Version, err)
	}

	// 12: the person publishes.
	var pub struct {
		Status           string `json:"status"`
		PublishedVersion int    `json:"published_version"`
	}
	if code := d.call(d.tokens["paula"], "POST", "/v1/proposals/"+r2.Proposal.ID+"/publish", nil, &pub); code != http.StatusOK || pub.Status != "published" || pub.PublishedVersion != 2 {
		t.Fatalf("publish = %d %+v", code, pub)
	}
	v2, err := d.eng.GetDefinition(context.Background(), d.tenant, "rechnungsfreigabe", 2)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(v2.Code, `approve("management"`) || v2.Version != 2 {
		t.Errorf("version 2 is not the proposal: %d", v2.Version)
	}
	if !reflect.DeepEqual(v1.Triggers, v2.Triggers) || len(v2.Triggers.Cron) != 1 {
		t.Errorf("triggers moved: v1 %+v, v2 %+v", v1.Triggers, v2.Triggers)
	}
	if v2.WatchCount <= 0 {
		t.Errorf("version 2 is not watched: %d", v2.WatchCount)
	}
	if !reflect.DeepEqual(v1.Agents, v2.Agents) {
		t.Errorf("agent pins moved: %v -> %v", v1.Agents, v2.Agents)
	}
	if got := d.caseOf(c.ID).Status; got != "closed" {
		t.Errorf("case is %s after publishing", got)
	}

	eventually(t, "the authoring instance to complete", func() bool { s, _ := d.instance(inst); return s == "completed" })
	_, out := d.instance(inst)
	if out["status"] != "ready" || out["fall"] != c.ID || out["vorschlag"] != r2.Proposal.ID || out["runden"] != float64(2) {
		t.Errorf("autorenlauf returned %v", out)
	}
}

// TestAutorenlauf_ABoundaryNobodyWritesStaysBlocked is the mutation of the
// test above: the second writer submits a scenario that looks right and does
// not touch the boundary. The engine keeps the proposal blocked, a person
// cannot publish it, and version 1 stays the latest.
func TestAutorenlauf_ABoundaryNobodyWritesStaysBlocked(t *testing.T) {
	d := setup(t, misleads())
	inst := d.start()
	d.confirm(d.openCase())

	r1 := d.proposal(1)
	r2 := d.proposal(2)
	if r1.Proposal.Status != "blocked" || r2.Proposal.Status != "blocked" {
		t.Fatalf("revisions are %s and %s, want both blocked", r1.Proposal.Status, r2.Proposal.Status)
	}
	if !contains(r2.Blockers, "Grenze von 'über 50 000'") || contains(r2.Blockers, "K3") {
		t.Errorf("revision 2 blockers = %q: the boundary must survive and K3 be covered", r2.Blockers)
	}
	if code := d.call(d.tokens["paula"], "POST", "/v1/proposals/"+r2.Proposal.ID+"/publish", nil, nil); code == http.StatusOK {
		t.Error("a blocked proposal was published")
	}
	if v, err := d.eng.GetDefinition(context.Background(), d.tenant, "rechnungsfreigabe", 0); err != nil || v.Version != 1 {
		t.Errorf("latest version = %d %v, want 1", v.Version, err)
	}
	eventually(t, "the authoring instance to end", func() bool { s, _ := d.instance(inst); return s == "completed" })
	if _, out := d.instance(inst); out["status"] != "blocked" {
		t.Errorf("autorenlauf returned %v, want blocked", out)
	}
}
