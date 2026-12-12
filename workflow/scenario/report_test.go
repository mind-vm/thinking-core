package scenario

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden report")

// The report is read by CLIs, CI and assistants, so its JSON is the contract.
// This fails on any rename, drop or reorder; adding a field means regenerating
// the golden file on purpose (go test -run Golden -update).
func TestReportGolden(t *testing.T) {
	run := Result{
		Run:    1,
		Status: StatusWaiting,
		WaitingFor: &WaitingForInfo{
			Kind: "approval", Call: "createInvoice",
			Question: "Create invoice?", Reason: "amount above limit", Roles: []string{"finance"},
		},
		Answer: "R-1",
		Calls: []CallEntry{
			{Seq: 3, Index: 0, Name: "crm.lookup", Class: "read", Args: raw(`"4711"`), Targets: []string{},
				Verdict: "allow", Source: "scenario", Result: json.RawMessage(`{"id":"K-7"}`),
				Line: 4, Col: 21, Sites: [][2]int{{4, 21}, {9, 3}}},
			{Seq: 3, Index: 1, Name: "exec", Class: "exec", Verdict: "gap", Source: "", Error: "exec is not available in this run, so it was not called."},
		},
		Approvals: []ApprovalEntry{{Call: "createInvoice", Seq: 3, Index: 2, Question: "Create invoice?", Reason: "amount above limit", Roles: []string{"finance"}, Answer: "approve"}},
		Inputs:    []InputEntry{{Question: "Which customer?", Answer: json.RawMessage(`"Müller"`)}},
		Effects: []EffectEntry{{Name: "sendEmail", Class: "irreversible", Args: raw(`{"to":"a@b.c"}`),
			Targets: []string{"a@b.c"}, Outbox: false}},
		Gaps:       []Gap{{Name: "exec", Seq: 3, Index: 1, Why: "a command's output depends on the machine; answer it under functions:"}},
		Unused:     []string{"answers.approvals.deleteInvoice"},
		Model:      ModelUsage{Calls: 2},
		Duration:   Duration{SimulatedMs: 172800000, WallMs: 41},
		World:      map[string]json.RawMessage{"workspace/notes.md": json.RawMessage(`"hello"`)},
		Transcript: []TranscriptEntry{{Seq: 1, Type: "user", Content: "Bitte Rechnung senden"}},
		Expect: &ExpectResult{Passed: false, Checks: []Check{
			{Check: "gaps", Passed: false, Detail: "[exec] had no answer"},
		}},
	}
	// A second, nearly empty run pins the normalised form: lists are [] and
	// never null.
	empty := Result{Run: 2, Status: StatusCompleted}

	rep := NewReport("rechnung-ueber-limit", DefinitionRef{ID: "invoicing", Version: 4}, []Result{run, empty})
	got, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')

	path := filepath.Join("testdata", "report_v1.golden.json")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden (run with -update to create): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("report JSON changed; if intended and additive, rerun with -update\n--- got ---\n%s", got)
	}
	if rep.ReportVersion != 1 {
		t.Errorf("report_version = %d", rep.ReportVersion)
	}
	if rep.Summary.Runs != 2 || rep.Summary.Passed != 1 {
		t.Errorf("summary = %+v (a failed expectation must not count as passed)", rep.Summary)
	}
}

func TestResultPassed(t *testing.T) {
	cases := []struct {
		r    Result
		want bool
	}{
		{Result{Status: StatusCompleted}, true},
		{Result{Status: StatusError}, false},
		{Result{Status: StatusCompleted, Expect: &ExpectResult{Passed: false}}, false},
		{Result{Status: StatusWaiting, Expect: &ExpectResult{Passed: true}}, true},
	}
	for i, c := range cases {
		if got := c.r.Passed(); got != c.want {
			t.Errorf("case %d: %v", i, got)
		}
	}
}
