package scenario

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

const fullYAML = `
name: rechnung-ueber-limit
agent: invoicing
input: "Bitte Rechnung senden"
followups: ["und noch eine"]
state: {count: 2}
start: 2026-03-02T09:00:00Z
seed: 7
model: scripted
llm:
  - script: |
      createInvoice("K-7", 12500)
  - text: "prose reply"
world:
  workspace/notes.md: "hello"
  invoices/R-9: { id: R-9, amount: 12500, paid: false }
  counter: 3
  gone: null
functions:
  crm.lookup:    { returns: { id: "K-7" } }
  nothing:       { returns: null }
  createInvoice: { sequence: [ { returns: { id: "R-1" } }, { error: "gesperrt" } ] }
  fetch:         { when: [ { args: ["https://a.test/x"], returns: { status: 200 } } ] }
answers:
  approvals:
    createInvoice: approve
    other: { decision: deny, reason: no, role: finance }
    many: [approve, deny]
  ask: ["Ja", { match: "Buchhaltung", answer: true }, { literal: 1 }]
expect:
  status: waiting
  waiting_for: { kind: approval, call: createInvoice }
  approvals: [ createInvoice, { call: other, roles: [finance], reason_contains: x } ]
  effects: [ { sendEmail: { to: a@b.c } }, { call: sendEmail, count: 2 } ]
  calls: [ { call: crm.lookup, count: 1 } ]
  never: [ deleteInvoice ]
  answer: { contains: "R-1" }
  allow_gaps: true
`

func TestParseYAMLAndJSONAgree(t *testing.T) {
	fromYAML, err := Parse([]byte(fullYAML))
	if err != nil {
		t.Fatal(err)
	}
	// Round-trip through JSON: the file format and the API body are the same
	// document, so a scenario must survive being written out and read back.
	b, err := json.Marshal(fromYAML)
	if err != nil {
		t.Fatal(err)
	}
	fromJSON, err := Parse(b)
	if err != nil {
		t.Fatalf("re-parse own JSON: %v\n%s", err, b)
	}
	if !reflect.DeepEqual(fromYAML, fromJSON) {
		t.Fatalf("YAML and JSON parse differ\nyaml: %+v\njson: %+v", fromYAML, fromJSON)
	}
	if err := fromYAML.Validate(); err != nil {
		t.Fatalf("full scenario should validate: %v", err)
	}
}

func TestParseValues(t *testing.T) {
	s, err := Parse([]byte(fullYAML))
	if err != nil {
		t.Fatal(err)
	}
	if got := s.StartTime(); !got.Equal(time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("start = %v", got)
	}
	if s.SeedValue() != 7 {
		t.Errorf("seed = %d", s.SeedValue())
	}
	// returns: null must stay distinguishable from no answer, or a function
	// that legitimately returns nothing would read as a gap.
	if got := string(s.Functions["nothing"].Returns); got != "null" {
		t.Errorf("returns: null parsed as %q", got)
	}
	if n := len(s.Functions["createInvoice"].Sequence); n != 2 {
		t.Errorf("sequence len %d", n)
	}
	if s.Functions["createInvoice"].Sequence[1].Error == nil || *s.Functions["createInvoice"].Sequence[1].Error != "gesperrt" {
		t.Errorf("sequence error lost")
	}
	ap := s.Answers.Approvals
	if !ap["createInvoice"].Repeat || ap["createInvoice"].Each[0].Decision != "approve" {
		t.Errorf("scalar approval: %+v", ap["createInvoice"])
	}
	if o := ap["other"].Each[0]; o.Decision != "deny" || o.Role != "finance" || o.Reason != "no" {
		t.Errorf("object approval: %+v", o)
	}
	if m := ap["many"]; m.Repeat || len(m.Each) != 2 {
		t.Errorf("list approval: %+v", m)
	}
	ask := s.Answers.Ask
	if ask[0].Match != "" || string(ask[0].Answer) != `"Ja"` {
		t.Errorf("bare ask: %+v", ask[0])
	}
	if ask[1].Match != "Buchhaltung" || string(ask[1].Answer) != "true" {
		t.Errorf("long ask: %+v", ask[1])
	}
	if ask[2].Match != "" || string(ask[2].Answer) != `{"literal":1}` {
		t.Errorf("literal object ask: %s", ask[2].Answer)
	}
	eff := s.Expect.Effects
	if !eff[0].Short || eff[0].Call != "sendEmail" || string(eff[0].Args[0]) != `{"to":"a@b.c"}` {
		t.Errorf("short effect: %+v", eff[0])
	}
	if eff[1].Short || eff[1].Count == nil || *eff[1].Count != 2 {
		t.Errorf("long effect: %+v", eff[1])
	}
	if s.Expect.Approvals[0].Call != "createInvoice" || s.Expect.Approvals[1].Roles[0] != "finance" {
		t.Errorf("approvals expect: %+v", s.Expect.Approvals)
	}
}

func TestParseDefaults(t *testing.T) {
	s, err := Parse([]byte("name: x\nagent: a\ninput: hi\nllm: [{text: ok}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !s.StartTime().Equal(DefaultStart) || s.SeedValue() != 1 || s.ModelKind() != ModelScripted {
		t.Errorf("defaults: %v %d %s", s.StartTime(), s.SeedValue(), s.ModelKind())
	}
}

// An unquoted date in an input must reach the agent as the text the author
// wrote, not as a time.Time re-rendered by the YAML library.
func TestParseKeepsTimestampLikeText(t *testing.T) {
	s, err := Parse([]byte("name: x\nagent: a\ninput: 2026-03-02\n"))
	if err != nil {
		t.Fatal(err)
	}
	if s.InputText() != "2026-03-02" {
		t.Errorf("input = %s", s.Input)
	}
}

func TestParseErrorsCarryThePath(t *testing.T) {
	cases := []struct {
		name, doc, path, contains string
	}{
		{"top-level unknown", "name: x\nagnt: a\n", "agnt", "unknown field"},
		{"nested unknown", "name: x\nexpect:\n  answer: {contain: x}\n", "expect.answer.contain", "unknown field"},
		{"in a map", "functions:\n  f: {return: 1}\n", "functions.f.return", "unknown field"},
		{"in a list", "llm:\n  - text: a\n  - txt: b\n", "llm[1].txt", "unknown field"},
		{"in a sequence", "functions:\n  f:\n    sequence: [{returns: 1}, {retuns: 2}]\n", "functions.f.sequence[1].retuns", "unknown field"},
		{"wrong type", "name: x\nseed: abc\n", "seed", "expected"},
		{"bad approval", "answers:\n  approvals:\n    f: [approve, 3]\n", "answers.approvals.f", "[1]"},
		{"bad approval object", "answers:\n  approvals:\n    f: {decison: approve}\n", "answers.approvals.f", "decison"},
		{"short effect with two keys", "expect:\n  effects: [{a: {}, b: {}}]\n", "expect.effects[0]", "exactly one key"},
		{"case is exact", "Name: x\n", "Name", "unknown field"},
		{"duplicate key", "name: x\nname: y\n", "name", "duplicate"},
		{"two documents", "name: x\n---\nname: y\n", "", "more than one"},
		{"empty", "", "", "empty"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse([]byte(c.doc))
			if err == nil {
				t.Fatal("expected an error")
			}
			se, ok := err.(*Error)
			if !ok {
				t.Fatalf("error type %T: %v", err, err)
			}
			if se.Path != c.path {
				t.Errorf("path = %q, want %q (%v)", se.Path, c.path, err)
			}
			if !strings.Contains(err.Error(), c.contains) {
				t.Errorf("error %q lacks %q", err, c.contains)
			}
		})
	}
}

func TestValidate(t *testing.T) {
	ok := func() *Scenario {
		return &Scenario{Name: "n", Agent: "a", Input: json.RawMessage(`"i"`), LLM: []LLMReply{{Text: "t"}}}
	}
	one := json.RawMessage(`1`)
	msg := "x"
	cases := []struct {
		name   string
		mutate func(*Scenario)
		want   string // substring of the error; "" means valid
	}{
		{"valid", func(*Scenario) {}, ""},
		{"no name", func(s *Scenario) { s.Name = "" }, "name: is required"},
		{"no agent", func(s *Scenario) { s.Agent = "" }, "agent:"},
		{"agent and definition", func(s *Scenario) { s.Definition = json.RawMessage(`{}`) }, "exclusive"},
		{"inline definition", func(s *Scenario) { s.Agent = ""; s.Definition = json.RawMessage(`{}`) }, ""},
		{"no input", func(s *Scenario) { s.Input = nil }, "input: is required"},
		{"real model", func(s *Scenario) { s.Model = "real" }, "model probes arrive in phase 2.2"},
		{"unknown model", func(s *Scenario) { s.Model = "gpt" }, `"gpt" is not scripted or real`},
		{"scripted without llm", func(s *Scenario) { s.LLM = nil }, "llm: model scripted needs"},
		{"empty llm reply", func(s *Scenario) { s.LLM = []LLMReply{{}} }, "llm[0]: needs script or text"},
		{"script and text", func(s *Scenario) { s.LLM = []LLMReply{{Script: "a", Text: "b"}} }, "exclusive"},
		{"func without answer", func(s *Scenario) { s.Functions = map[string]FuncAnswer{"f": {}} }, "functions.f: needs one of"},
		{"returns and error", func(s *Scenario) {
			s.Functions = map[string]FuncAnswer{"f": {Answer: Answer{Returns: one, Error: &msg}}}
		}, "exclusive"},
		{"returns and sequence", func(s *Scenario) {
			s.Functions = map[string]FuncAnswer{"f": {Answer: Answer{Returns: one}, Sequence: []Answer{{Returns: one}}}}
		}, "exclusive"},
		{"sequence and when", func(s *Scenario) {
			s.Functions = map[string]FuncAnswer{"f": {Sequence: []Answer{{Returns: one}}, When: []WhenAnswer{{Answer: Answer{Returns: one}}}}}
		}, "exclusive"},
		{"null return is an answer", func(s *Scenario) {
			s.Functions = map[string]FuncAnswer{"f": {Answer: Answer{Returns: json.RawMessage("null")}}}
		}, ""},
		{"empty sequence", func(s *Scenario) { s.Functions = map[string]FuncAnswer{"f": {Sequence: []Answer{}}} }, "functions.f.sequence: is empty"},
		{"sequence entry empty", func(s *Scenario) { s.Functions = map[string]FuncAnswer{"f": {Sequence: []Answer{{}}}} }, "functions.f.sequence[0]: needs exactly one"},
		{"when entry empty", func(s *Scenario) { s.Functions = map[string]FuncAnswer{"f": {When: []WhenAnswer{{}}}} }, "functions.f.when[0]: needs exactly one"},
		{"bad decision", func(s *Scenario) {
			s.Answers.Approvals = map[string]ApprovalAnswers{"f": {Repeat: true, Each: []ApprovalAnswer{{Decision: "maybe"}}}}
		}, `answers.approvals.f: decision "maybe"`},
		{"bad decision in list", func(s *Scenario) {
			s.Answers.Approvals = map[string]ApprovalAnswers{"f": {Each: []ApprovalAnswer{{Decision: "approve"}, {Decision: ""}}}}
		}, "answers.approvals.f[1]"},
		{"bad status", func(s *Scenario) { s.Expect = &Expect{Status: "done"} }, `expect.status: "done"`},
		{"each status", func(s *Scenario) { s.Expect = &Expect{Status: "paused"} }, ""},
		{"bad waiting kind", func(s *Scenario) { s.Expect = &Expect{WaitingFor: &WaitingFor{Kind: "nap"}} }, "expect.waiting_for.kind"},
		{"waiting_for contradicts status", func(s *Scenario) {
			s.Expect = &Expect{Status: "completed", WaitingFor: &WaitingFor{Kind: "ask"}}
		}, "contradicts status"},
		{"no matcher", func(s *Scenario) { s.Expect = &Expect{Answer: &AnswerExpect{}} }, "expect.answer: needs exactly one"},
		{"two matchers", func(s *Scenario) { s.Expect = &Expect{Answer: &AnswerExpect{Equals: &msg, Contains: &msg}} }, "expect.answer: needs exactly one"},
		{"bad regexp", func(s *Scenario) { bad := "("; s.Expect = &Expect{Answer: &AnswerExpect{Matches: &bad}} }, "expect.answer.matches"},
		{"bad answer json", func(s *Scenario) { s.Expect = &Expect{Answer: &AnswerExpect{JSON: json.RawMessage(`{`)}} }, "expect.answer.json"},
		{"negative count", func(s *Scenario) {
			n := -1
			s.Expect = &Expect{Calls: []CallExpect{{Call: "f", Count: &n}}}
		}, "expect.calls[0].count"},
		{"call without name", func(s *Scenario) { s.Expect = &Expect{Calls: []CallExpect{{}}} }, "expect.calls[0]: needs a call name"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := ok()
			c.mutate(s)
			err := s.Validate()
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case c.want != "" && err == nil:
				t.Fatalf("expected error containing %q", c.want)
			case c.want != "" && !strings.Contains(err.Error(), c.want):
				t.Fatalf("error %q lacks %q", err, c.want)
			}
		})
	}
}

// One round of fixes beats one error per round: an assistant editing the file
// pays a turn for every message.
func TestValidateReportsEveryProblem(t *testing.T) {
	s := &Scenario{Model: "real"}
	err := s.Validate()
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"name:", "agent:", "input:", "model:"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

// The world seeds the packs' simulated state, which holds records as well as
// file text, so a value is any JSON; null must survive as null.
func TestParseWorldHoldsAnyJSON(t *testing.T) {
	s, err := Parse([]byte(fullYAML))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"workspace/notes.md": `"hello"`,
		"invoices/R-9":       `{"amount":12500,"id":"R-9","paid":false}`,
		"counter":            `3`,
		"gone":               `null`,
	}
	for k, v := range want {
		got, ok := s.World[k]
		if !ok || string(got) != v {
			t.Errorf("world[%s] = %s (present %v), want %s", k, got, ok, v)
		}
	}
	if _, ok := s.World["absent"]; ok {
		t.Error("absent key present")
	}
}

func TestCriteria_ParsedAndValidated(t *testing.T) {
	ok := "name: a\nworkflow: w\ninput: {}\ncriteria: [K1, K12, K123]\n"
	s, err := Parse([]byte(ok))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Validate(); err != nil || len(s.Criteria) != 3 {
		t.Fatalf("criteria %v: %v", s.Criteria, err)
	}
	for _, bad := range []string{"K", "k1", "K1234", "1", "K1 ", "X1"} {
		s := &Scenario{Name: "a", Workflow: "w", Input: []byte(`{}`), Criteria: []string{bad}}
		err := s.Validate()
		if err == nil || !strings.Contains(err.Error(), "criteria[0]") {
			t.Errorf("criterion %q: err = %v, want a criteria[0] error", bad, err)
		}
	}
}
