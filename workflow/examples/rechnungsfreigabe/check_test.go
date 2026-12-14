package rechnungsfreigabe_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/cmd/workflow/cli"
	"github.com/mind-vm/thinking-core/workflow/examples/rechnungsfreigabe/host"
)

var exampleCriteria = []workflow.Criterion{
	{ID: "K1", Text: "Über 10 000 EUR wird nie ohne Freigabe der Buchhaltung gebucht oder verschickt."},
	{ID: "K2", Text: "Genau 10 000 EUR geht ohne Freigabe durch."},
	{ID: "K3", Text: "Eine Ablehnung oder ein Fristablauf bucht nichts und verschickt nichts."},
	{ID: "K4", Text: "Ohne Zahlung nach der Mahnfrist geht eine Erinnerung hinaus."},
	{ID: "K5", Text: "Das Anschreiben hält den Versand nicht auf."},
}

// check runs `workflow propose-check` over the example with the shipped
// scenarios except those named in skip, as a CI job would.
func check(t *testing.T, extra []string, skip ...string) (int, workflow.ProposalCheck) {
	t.Helper()
	dir := t.TempDir()
	ents, err := os.ReadDir("scenarios")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.Contains(strings.Join(skip, " "), strings.TrimSuffix(e.Name(), ".yaml")) {
			continue
		}
		b, err := os.ReadFile(filepath.Join("scenarios", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, e.Name()), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cb, err := json.Marshal(exampleCriteria)
	if err != nil {
		t.Fatal(err)
	}
	crit := filepath.Join(t.TempDir(), "criteria.json")
	if err := os.WriteFile(crit, cb, 0o644); err != nil {
		t.Fatal(err)
	}
	caps, effects := host.New(host.Backend{})
	var stdout, stderr bytes.Buffer
	args := append([]string{"propose-check", "--file", "rechnungsfreigabe.json", "--definitions", ".", "--scenarios", dir, "--criteria", crit}, extra...)
	code := cli.Run(context.Background(), args, &stdout, &stderr, cli.Options{Capabilities: caps, Effects: effects})
	var pc workflow.ProposalCheck
	if err := json.Unmarshal(stdout.Bytes(), &pc); err != nil {
		t.Fatalf("exit %d: %v\n%s", code, stderr.String(), stdout.String())
	}
	return code, pc
}

func survivors(pc workflow.ProposalCheck) []string {
	var out []string
	for _, m := range pc.Mutants {
		if m.Outcome == workflow.MutantSurvived {
			out = append(out, m.Label)
		}
	}
	return out
}

func hasBlocker(pc workflow.ProposalCheck, sub string) bool {
	for _, b := range pc.Blockers {
		if strings.Contains(b, sub) {
			return true
		}
	}
	return false
}

// The shipped scenarios are enough for the engine's own check: every
// criterion has one, every stage and way is walked, and every wrong copy of
// the code fails one of them.
func TestExampleIsReady(t *testing.T) {
	code, pc := check(t, nil)
	if code != 0 || pc.Status != workflow.CheckReady {
		t.Fatalf("exit %d, status %s, blockers %q", code, pc.Status, pc.Blockers)
	}
	if !pc.MutantsRun || len(pc.Mutants) != 7 || pc.Capped {
		t.Fatalf("mutants run=%v count=%d capped=%v, want 7 uncapped", pc.MutantsRun, len(pc.Mutants), pc.Capped)
	}
	for _, m := range pc.Mutants {
		if m.Outcome != workflow.MutantKilled || m.KilledBy == "" {
			t.Errorf("%s (%s) is %s", m.ID, m.Label, m.Outcome)
		}
	}
	if len(pc.Obligations) != 0 {
		t.Errorf("obligations left: %+v", pc.Obligations)
	}
}

// Without the scenario at exactly the limit nothing tells > from >=.
func TestExampleWithoutTheBoundaryScenario(t *testing.T) {
	code, pc := check(t, nil, "genau_10000")
	if code != 1 || pc.Status != workflow.CheckBlocked {
		t.Fatalf("exit %d, status %s", code, pc.Status)
	}
	want := "Grenze von 'über Limit' (> statt >=)"
	if got := survivors(pc); len(got) != 1 || got[0] != want {
		t.Fatalf("survivors = %q, want only %q", got, want)
	}
	if !hasBlocker(pc, want+": kein Szenario merkt es") {
		t.Errorf("blockers = %q", pc.Blockers)
	}
}

// Without the refusal nothing walks the approval's other way. The wrong copy
// that always approves is still caught: ueber_limit_freigegeben expects the
// question to be asked, and the copy never asks. Which of the two catches
// what is the point of reporting obligations and counter-tests apart.
func TestExampleWithoutTheRefusal(t *testing.T) {
	// freigabe_laeuft_ab also ends the approval without a yes; it is kept out
	// so the refusal is the one scenario that was covering the way.
	code, pc := check(t, nil, "ueber_limit_abgelehnt", "freigabe_laeuft_ab")
	var arm bool
	for _, ob := range pc.Obligations {
		if ob.Kind == "arm" && ob.Way == "rejected" {
			arm = true
		}
	}
	if code != 1 || !arm {
		t.Errorf("exit %d, obligations = %+v, want the rejected way of the approval", code, pc.Obligations)
	}
	if got := survivors(pc); len(got) != 0 {
		t.Errorf("survivors = %q, want none", got)
	}
}

func TestExampleCriterionWithoutScenario(t *testing.T) {
	_, pc := check(t, nil, "nicht_bezahlt_erinnerung")
	if !hasBlocker(pc, "criterion K4 has no passing scenario") {
		t.Errorf("blockers = %q", pc.Blockers)
	}
}

func TestExampleDeadline(t *testing.T) {
	code, pc := check(t, []string{"--deadline", "1ns"})
	if code != 1 || pc.Status != workflow.CheckBlocked || !pc.TimedOut || !hasBlocker(pc, "exceeded its time") {
		t.Fatalf("exit %d status %s timed_out %v blockers %q", code, pc.Status, pc.TimedOut, pc.Blockers)
	}
}
