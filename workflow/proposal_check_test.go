package workflow

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow/mutant"
	"github.com/mind-vm/thinking-core/workflow/scenario"
)

const checkCode = `const k = agent("klassifizieren", { n: input.n });
stage("a");
if (when("groß", k.n > 10)) return { s: "gross" };
stage("b");
return { s: "klein" };
`

func checkDef() Definition {
	return Definition{ID: "wf", Kind: KindWorkflow, Code: checkCode, Agents: map[string]int{"klassifizieren": 1}}
}

// checkAgents gives the child an output schema: without a definition a stub is
// delivered as plain text, and k.n would be undefined.
func checkAgents() map[string]Definition {
	return map[string]Definition{"klassifizieren": {ID: "klassifizieren", Kind: KindAgent, Version: 1,
		OutputSchema: []byte(`{"type":"object","required":["n"],"properties":{"n":{"type":"number"}}}`)}}
}

func checkScenario(t *testing.T, name string, n int, want string, criteria ...string) *scenario.Scenario {
	t.Helper()
	y := "name: " + name + "\nworkflow: wf\ninput: { n: " + itoa(n) + " }\n" +
		"agents:\n  klassifizieren: { returns: { n: " + itoa(n) + " } }\n" +
		"expect:\n  status: completed\n  output: { s: " + want + " }\n"
	if len(criteria) > 0 {
		y += "criteria: [" + strings.Join(criteria, ", ") + "]\n"
	}
	sc, err := scenario.Parse([]byte(y))
	if err != nil {
		t.Fatal(err)
	}
	if err := sc.Validate(); err != nil {
		t.Fatal(err)
	}
	return sc
}

func itoa(n int) string {
	return strconv.Itoa(n)
}

func fullSet(t *testing.T) []*scenario.Scenario {
	return []*scenario.Scenario{
		checkScenario(t, "gross", 11, "gross", "K1"),
		checkScenario(t, "grenze", 10, "klein", "K2"),
		checkScenario(t, "klein", 5, "klein"),
	}
}

var checkCriteria = []Criterion{{ID: "K1", Text: "groß"}, {ID: "K2", Text: "Grenze"}}

func mustCheck(t *testing.T, in CheckInput) *ProposalCheck {
	t.Helper()
	pc, err := CheckProposal(context.Background(), Options{}, in)
	if err != nil {
		t.Fatal(err)
	}
	return pc
}

func TestCheckProposal_Ready(t *testing.T) {
	pc := mustCheck(t, CheckInput{Definition: checkDef(), Agents: checkAgents(), Scenarios: fullSet(t), Criteria: checkCriteria})
	if pc.Status != CheckReady || len(pc.Blockers) != 0 {
		t.Fatalf("status %s blockers %q", pc.Status, pc.Blockers)
	}
	if !pc.MutantsRun || len(pc.Mutants) != 2 {
		t.Fatalf("mutants run=%v %+v", pc.MutantsRun, pc.Mutants)
	}
	for _, m := range pc.Mutants {
		if m.Outcome != MutantKilled || m.KilledBy == "" {
			t.Errorf("%+v", m)
		}
	}
}

func TestCheckProposal_BoundaryScenarioMissing(t *testing.T) {
	set := []*scenario.Scenario{fullSet(t)[0], fullSet(t)[2]}
	pc := mustCheck(t, CheckInput{Definition: checkDef(), Agents: checkAgents(), Scenarios: set, Criteria: checkCriteria[:1]})
	if pc.Status != CheckBlocked {
		t.Fatalf("status %s", pc.Status)
	}
	want := "Grenze von 'groß' (> statt >=): kein Szenario merkt es"
	if len(pc.Blockers) != 1 || pc.Blockers[0] != want {
		t.Fatalf("blockers = %q, want %q", pc.Blockers, want)
	}
	for _, b := range pc.Blockers {
		if strings.Contains(b, "k.n") {
			t.Errorf("a survivor shows code: %s", b)
		}
	}
}

// A draft whose scenarios already fail proves nothing by outliving a copy.
func TestCheckProposal_FailingBaselineRunsNoMutants(t *testing.T) {
	set := fullSet(t)
	set[2] = checkScenario(t, "klein", 5, "gross")
	pc := mustCheck(t, CheckInput{Definition: checkDef(), Agents: checkAgents(), Scenarios: set})
	if pc.Status != CheckBlocked || pc.MutantsRun || len(pc.Mutants) != 0 {
		t.Fatalf("status %s, mutants run %v (%d)", pc.Status, pc.MutantsRun, len(pc.Mutants))
	}
	if !strings.Contains(strings.Join(pc.Blockers, "\n"), "scenario klein fails") {
		t.Errorf("blockers = %q", pc.Blockers)
	}
}

func TestCheckProposal_CriterionWithoutPassingScenario(t *testing.T) {
	cs := append([]Criterion{}, checkCriteria...)
	cs = append(cs, Criterion{ID: "K3", Text: "keins"})
	pc := mustCheck(t, CheckInput{Definition: checkDef(), Agents: checkAgents(), Scenarios: fullSet(t), Criteria: cs})
	if pc.Status != CheckBlocked || len(pc.Blockers) != 1 || pc.Blockers[0] != "criterion K3 has no passing scenario" {
		t.Fatalf("status %s blockers %q", pc.Status, pc.Blockers)
	}
	// A scenario that fails cannot stand for its criterion.
	set := fullSet(t)
	set[0] = checkScenario(t, "gross", 11, "klein", "K1")
	pc = mustCheck(t, CheckInput{Definition: checkDef(), Agents: checkAgents(), Scenarios: set, Criteria: checkCriteria})
	if !strings.Contains(strings.Join(pc.Blockers, "\n"), "criterion K1 has no passing scenario") {
		t.Errorf("blockers = %q", pc.Blockers)
	}
}

func TestCheckProposal_UnknownCriterionOnScenario(t *testing.T) {
	set := fullSet(t)
	set[2] = checkScenario(t, "klein", 5, "klein", "K9")
	pc := mustCheck(t, CheckInput{Definition: checkDef(), Agents: checkAgents(), Scenarios: set, Criteria: checkCriteria})
	if !strings.Contains(strings.Join(pc.Blockers, "\n"), "names criterion K9") {
		t.Errorf("blockers = %q", pc.Blockers)
	}
}

func TestCheckProposal_UncoveredStageIsABlocker(t *testing.T) {
	// Only the large case: stage b and the else way are reached by no run.
	pc := mustCheck(t, CheckInput{Definition: checkDef(), Agents: checkAgents(), Scenarios: fullSet(t)[:1]})
	joined := strings.Join(pc.Blockers, "\n")
	if pc.Status != CheckBlocked || !strings.Contains(joined, "stage 'b' is reached by no scenario") || len(pc.Obligations) == 0 {
		t.Fatalf("status %s blockers %q obligations %+v", pc.Status, pc.Blockers, pc.Obligations)
	}
}

func TestCheckProposal_DeadlineBlocks(t *testing.T) {
	pc := mustCheck(t, CheckInput{Definition: checkDef(), Agents: checkAgents(), Scenarios: fullSet(t), Criteria: checkCriteria, Deadline: time.Nanosecond})
	if pc.Status != CheckBlocked || !pc.TimedOut || !strings.Contains(strings.Join(pc.Blockers, "\n"), "check exceeded its time") {
		t.Fatalf("status %s timed_out %v blockers %q", pc.Status, pc.TimedOut, pc.Blockers)
	}
}

func TestCheckProposal_CallerCancelIsAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := CheckProposal(ctx, Options{}, CheckInput{Definition: checkDef(), Agents: checkAgents(), Scenarios: fullSet(t)}); err == nil {
		t.Fatal("a cancelled caller got a verdict")
	}
}

func TestCheckProposal_CapMarksTheReport(t *testing.T) {
	pc := mustCheck(t, CheckInput{Definition: checkDef(), Agents: checkAgents(), Scenarios: fullSet(t), MaxMutants: 1})
	if !pc.Capped || len(pc.Mutants) != 1 {
		t.Fatalf("capped %v mutants %d", pc.Capped, len(pc.Mutants))
	}
}

// A copy the engine refuses to run is listed and blocks nothing; counting it
// as caught would let a broken operator look like a strong test suite.
func TestRunMutant_InvalidIsNeitherKilledNorSurvived(t *testing.T) {
	in := CheckInput{Definition: checkDef(), Agents: checkAgents(), Scenarios: fullSet(t)}
	res := runMutant(context.Background(), Options{}, in, mutant.Mutant{ID: "M1", Kind: mutant.WhenNegate, Label: "x", Code: "const = ;"})
	if res.Outcome != MutantInvalid || res.KilledBy != "" {
		t.Fatalf("%+v", res)
	}
}

func TestCheckProposal_AgentDefinitionIsRefused(t *testing.T) {
	_, err := CheckProposal(context.Background(), Options{}, CheckInput{Definition: Definition{ID: "a", Kind: KindAgent}})
	if err == nil {
		t.Fatal("an agent was checked")
	}
}

// CI's SIGTERM in the middle of the counter-tests must not read as "ready".
func TestCheckProposal_CancelDuringMutantsIsAnErrorNeverReady(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	in := CheckInput{Definition: checkDef(), Agents: checkAgents(), Scenarios: fullSet(t), Criteria: checkCriteria,
		afterMutant: cancel}
	pc, err := CheckProposal(ctx, Options{}, in)
	if err == nil || pc != nil {
		t.Fatalf("got %+v, %v; want an error and no verdict", pc, err)
	}
}

func TestCheckProposal_ScenarioWithoutExpectChecksNothing(t *testing.T) {
	set := fullSet(t)
	noExpect := *set[0]
	noExpect.Expect = nil
	set[0] = &noExpect
	pc := mustCheck(t, CheckInput{Definition: checkDef(), Agents: checkAgents(), Scenarios: set, Criteria: checkCriteria})
	joined := strings.Join(pc.Blockers, "\n")
	if pc.Status != CheckBlocked || !strings.Contains(joined, "scenario gross checks nothing (no expect)") {
		t.Fatalf("status %s blockers %q", pc.Status, pc.Blockers)
	}
	// It stands for no criterion.
	if !strings.Contains(joined, "criterion K1 has no passing scenario") {
		t.Errorf("a scenario without expect counted for K1: %q", pc.Blockers)
	}
	// An expect that holds no check is the same.
	empty := *set[1]
	empty.Expect = &scenario.Expect{}
	set[1] = &empty
	pc = mustCheck(t, CheckInput{Definition: checkDef(), Agents: checkAgents(), Scenarios: set, Criteria: checkCriteria})
	if !strings.Contains(strings.Join(pc.Blockers, "\n"), "scenario grenze checks nothing") {
		t.Errorf("blockers = %q", pc.Blockers)
	}
}

func TestCheckProposal_AllMutantsInvalidBlocks(t *testing.T) {
	broken := func(string, []string) []mutant.Mutant {
		return []mutant.Mutant{{ID: "M1", Kind: mutant.ApproveTrue, Label: "Freigabe 'x' wird immer erteilt", Line: 1, Code: "const = ;"}}
	}
	pc := mustCheck(t, CheckInput{Definition: checkDef(), Agents: checkAgents(), Scenarios: fullSet(t), Criteria: checkCriteria, genMutants: broken})
	if pc.Status != CheckBlocked || len(pc.Mutants) != 1 || pc.Mutants[0].Outcome != MutantInvalid || pc.Mutants[0].Detail == "" {
		t.Fatalf("status %s mutants %+v", pc.Status, pc.Mutants)
	}
	if !strings.Contains(strings.Join(pc.Blockers, "\n"), "no counter-test could be built") {
		t.Errorf("blockers = %q", pc.Blockers)
	}
}

func TestCheckProposal_NoCriteriaBlocks(t *testing.T) {
	pc := mustCheck(t, CheckInput{Definition: checkDef(), Agents: checkAgents(), Scenarios: fullSet(t)})
	if pc.Status != CheckBlocked || !strings.Contains(strings.Join(pc.Blockers, "\n"), "no acceptance criteria") {
		t.Fatalf("status %s blockers %q", pc.Status, pc.Blockers)
	}
}

// A loop, and a try in it: what ran in the body proves the way into it, and a
// child that failed the way to its handler.
func TestCheckProposal_Loops(t *testing.T) {
	const one = `{ returns: { n: 1 } }`
	for name, c := range map[string]struct{ code, answers, blocked string }{
		"for": {`const out = [];
for (const m of input.mails) {
  const k = agent("klassifizieren", m);
  out.push(k.n);
}
return { out };`, one, ""},
		"while": {`let i = 0;
while (when("noch eine", i < input.mails.length)) {
  agent("klassifizieren", input.mails[i]);
  i = i + 1;
}
return i;`, one, ""},
		"catch": {`const out = [];
for (const m of input.mails) {
  let k;
  try { k = agent("klassifizieren", m); } catch (e) { out.push("fehlt"); continue; }
  out.push(k.n);
}
return { out };`, `{ sequence: [ { error: kaputt }, ` + one + ` ] }`, ""},
		"the catch is never tried": {`const out = [];
for (const m of input.mails) {
  let k;
  try { k = agent("klassifizieren", m); } catch (e) { out.push("fehlt"); continue; }
  out.push(k.n);
}
return { out };`, one, "bei Fehler: bei Fehler"},
		"catch around all": {`let r = "nichts";
try { r = all([() => agent("klassifizieren", 1), () => agent("klassifizieren", 2)], { timeout: ms("1h") }); } catch (e) { r = String(e.name); }
return r;`, `{ sequence: [ ` + one + `, { error: kaputt } ] }`, ""},
		"the body is never entered": {`for (const m of input.none) { agent("klassifizieren", m); }
return 1;`, one, "m of input.none is taken by no scenario"},
	} {
		t.Run(name, func(t *testing.T) {
			sc, err := scenario.Parse([]byte("name: a\nworkflow: wf\ncriteria: [K1]\ninput: { mails: [1, 2], none: [] }\nagents: { klassifizieren: " + c.answers + " }\nexpect: { status: completed }"))
			if err != nil {
				t.Fatal(err)
			}
			d := checkDef()
			d.Code = c.code
			pc, err := CheckProposal(context.Background(), Options{}, CheckInput{Definition: d, Agents: checkAgents(), Scenarios: []*scenario.Scenario{sc}, Criteria: checkCriteria[:1],
				genMutants: func(string, []string) []mutant.Mutant { return nil }})
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Join(pc.Blockers, "; ")
			if (c.blocked == "") != (got == "") || !strings.Contains(got, c.blocked) {
				t.Errorf("blockers %q, want %q", got, c.blocked)
			}
		})
	}
}
