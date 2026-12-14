package scenario

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func richCase() Case {
	return Case{
		Instance: "e6428004-9a1e-4555-b8bc-5ca85a4ea6ee",
		Workflow: "wf@3",
		Input:    json.RawMessage(`{"when":"2026-03-02","flag":"true","big":12345678901,"f":1.5,"multi":"a\nb","list":[1,"x",null]}`),
		Origin:   OriginWebhook,
		Start:    time.Date(2026, 3, 2, 9, 30, 0, 123_000_000, time.UTC),
		Calls: []CaseCall{
			{Name: "crm.lookup", Result: json.RawMessage(`{"id":"K-7","n":3}`)},
			{Name: "crm.lookup", Err: "no such customer"},
			{Name: "vault.write", Marked: true, Result: json.RawMessage(`null`)},
			{Name: "mail", Result: json.RawMessage(`"sent: 12:30"`)},
		},
		Unrecorded: []string{"vault.read"},
		Signals:    []SignalAnswer{{Name: "go", Payload: json.RawMessage(`{"n":3}`), At: "157ms"}},
		Approvals: map[string]ApprovalAnswers{
			"approve:finance": {Each: []ApprovalAnswer{{Decision: DecisionApprove, Role: "finance"}, {Decision: DecisionDeny, Reason: "too much: 5"}}},
		},
		Ask:      []AskAnswer{{Answer: json.RawMessage(`"yes"`)}},
		Children: map[string][]Answer{"clerk": {{Returns: json.RawMessage(`"one"`)}, {Error: strp("the agent failed")}, {Never: true, Error: strp("cut off")}}},
		Real: RealSide{
			Status: StatusCompleted, Output: json.RawMessage(`{"ok":true,"n":1}`),
			Effects: []RealEffect{
				{Name: "mail", Args: json.RawMessage(`[{"to":"a@x.example"}]`)},
				{Name: "mail", Args: json.RawMessage(`["` + strings.Repeat("x", 10) + `…"]`)},
			},
			Approvals: []RealApproval{{Func: "approve:finance", Status: "approved"}, {Func: "approve:finance", Status: "denied"}},
		},
	}
}

func strp(s string) *string { return &s }

// The file is the scenario: what MarshalCase writes parses back to exactly
// what FromCase built, and validates, whatever the values look like (a
// string that reads as a date, a bool or a number must stay a string).
func TestMarshalCase_RoundTrips(t *testing.T) {
	c := richCase()
	b, err := MarshalCase(c)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Parse(b)
	if err != nil {
		t.Fatalf("Parse: %v\n%s", err, b)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("Validate: %v\n%s", err, b)
	}
	want := FromCase(c)
	if !reflect.DeepEqual(got, want) {
		gj, _ := json.MarshalIndent(got, "", " ")
		wj, _ := json.MarshalIndent(want, "", " ")
		t.Fatalf("round trip differs\n got %s\nwant %s\nfile\n%s", gj, wj, b)
	}
	// Writing what was read changes nothing.
	again, err := MarshalCaseScenario(got)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(b), string(again)) {
		t.Errorf("second write differs:\n%s\nvs\n%s", b, again)
	}
}

func TestMarshalCase_HeaderWarnsAndListsWhatIsMissing(t *testing.T) {
	b, err := MarshalCase(richCase())
	if err != nil {
		t.Fatal(err)
	}
	head := string(b[:strings.Index(string(b), "name:")])
	for _, want := range []string{
		"production data", "Review it before committing",
		"Sensitive calls the record cannot hold: vault.read",
		"Math.random is not reproduced",
		"Children cut off in production", "clerk",
	} {
		if !strings.Contains(head, want) {
			t.Errorf("header lacks %q:\n%s", want, head)
		}
	}
	for _, l := range strings.Split(strings.TrimRight(head, "\n"), "\n") {
		if !strings.HasPrefix(l, "# ") {
			t.Errorf("header line %q is not a comment", l)
		}
	}
}

func TestFromCase_MapsRecordAndRealSide(t *testing.T) {
	s := FromCase(richCase())
	seq := s.Functions["crm.lookup"].Sequence
	if len(seq) != 2 || string(seq[0].Returns) != `{"id":"K-7","n":3}` || seq[1].Error == nil || *seq[1].Error != "no such customer" {
		t.Errorf("crm.lookup = %+v: a per-name sequence in call order, errors as error", seq)
	}
	if v := s.Functions["vault.write"].Sequence[0]; string(v.Returns) != "null" {
		t.Errorf("a marked Sensitive write = %+v, want returns: null", v)
	}
	if _, ok := s.Functions["vault.read"]; ok {
		t.Error("an unrecorded call has an answer")
	}
	if s.Expect.AllowGaps {
		t.Error("allow_gaps must stay false: a gap is what the header promises")
	}
	if len(s.Expect.Approvals) != 1 {
		t.Errorf("approvals = %+v, want the one function asked", s.Expect.Approvals)
	}
	// The clipped effect is matched by name and the count of that name.
	var named *EffectExpect
	for i := range s.Expect.Effects {
		if len(s.Expect.Effects[i].Args) == 0 {
			named = &s.Expect.Effects[i]
		}
	}
	if named == nil || named.Call != "mail" || named.Count == nil || *named.Count != 2 {
		t.Errorf("effects = %+v, want a name + count entry for the clipped one", s.Expect.Effects)
	}
	if s.Agents["clerk"].Sequence[2].Error == nil {
		t.Error("a cut off child has no file form but an error")
	}
}

func TestFromCase_KilledInstanceExpectsNoStatus(t *testing.T) {
	c := richCase()
	c.Real.Status = StatusKilled
	c.Real.Output = nil
	s := FromCase(c)
	if s.Expect.Status != "" || len(s.Expect.Output) != 0 {
		t.Errorf("expect = %+v, want no status and no output for a killed instance", s.Expect)
	}
	b, _ := MarshalCase(c)
	if !strings.Contains(string(b), "ended killed") {
		t.Errorf("the header does not say why there is no status:\n%s", b)
	}
}

// A record nobody will review is refused with what to do instead, not written
// into a repository.
func TestMarshalCase_RefusesWhatIsTooLarge(t *testing.T) {
	c := richCase()
	c.Calls = []CaseCall{{Name: "crm.lookup", Result: json.RawMessage(`"` + strings.Repeat("a", MaxCaseBytes) + `"`)}}
	_, err := MarshalCase(c)
	if err == nil || !strings.Contains(err.Error(), "byte limit") {
		t.Fatalf("err = %v, want a refusal that names the limit", err)
	}
}

// An instance that did nothing observable still says so: effects: [] is the
// expectation that nothing happened.
func TestMarshalCase_NothingHappenedIsAnExpectation(t *testing.T) {
	c := Case{Instance: "abc", Workflow: "wf@1", Input: json.RawMessage(`null`), Start: time.Unix(0, 0), Real: RealSide{Status: StatusCompleted}}
	b, err := MarshalCase(c)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Parse(b)
	if err != nil || got.Validate() != nil {
		t.Fatalf("%v %v\n%s", err, got.Validate(), b)
	}
	if got.Expect.Effects == nil || len(got.Expect.Effects) != 0 || got.Expect.Approvals == nil {
		t.Errorf("expect = %+v, want empty non-nil effects and approvals\n%s", got.Expect, b)
	}
}

// The case block is what the engine's guard reads, so it must survive the file:
// written by FromCase, in the YAML, and back, and absent from scenarios that
// are not cases.
func TestMarshalCase_CarriesTheCaseBlock(t *testing.T) {
	c := richCase()
	c.Replay = "11111111-2222-3333-4444-555555555555"
	c.ExportedAt = time.Date(2026, 12, 14, 9, 30, 0, 0, time.FixedZone("x", 3600))
	sc := FromCase(c)
	want := &CaseOrigin{Instance: c.Instance, Replay: c.Replay, ExportedAt: "2026-12-14T08:30:00Z"}
	if !reflect.DeepEqual(sc.Case, want) {
		t.Fatalf("case = %+v, want %+v", sc.Case, want)
	}
	b, err := MarshalCase(c)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "\ncase:\n  instance: "+c.Instance+"\n  replay: "+c.Replay+"\n  exported_at: ") {
		t.Errorf("no case block in\n%s", b)
	}
	got, err := Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Case, want) {
		t.Errorf("parsed case = %+v", got.Case)
	}
	plain, err := json.Marshal(&Scenario{Name: "n", Workflow: "w"})
	if err != nil || strings.Contains(string(plain), `"case"`) {
		t.Errorf("a scenario that is not a case says %s (%v)", plain, err)
	}
}
