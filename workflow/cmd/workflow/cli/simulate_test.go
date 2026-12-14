package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/cmd/workflow/cli"
)

const (
	defJSON = `{"id":"fetcher","model":"scripted","packs":["fetch"]}`
	script  = "  - script: |\n      answer(fetch('https://status.example.com/').body)\n"
	answerF = "functions:\n  fetch: { returns: { status: 200, body: ok, headers: {} } }\n"
	approve = "answers:\n  approvals: { fetch: approve }\n"
)

func sim(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var o, e bytes.Buffer
	code = cli.Run(context.Background(), append([]string{"simulate"}, args...), &o, &e, cli.Options{})
	return code, o.String(), e.String()
}

func write(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func scn(name, expect string, extra ...string) string {
	return "name: " + name + "\nagent: fetcher\ninput: go\nllm:\n" + script + strings.Join(extra, "") + expect
}

func TestSimulatePassAndFail(t *testing.T) {
	dir := t.TempDir()
	def := write(t, dir, "def.json", defJSON)
	pass := write(t, dir, "pass.yaml", scn("pass", "expect:\n  status: completed\n  answer: { equals: ok }\n", answerF, approve))
	fail := write(t, dir, "fail.yaml", scn("fail", "expect:\n  status: completed\n  answer: { equals: nope }\n", answerF, approve))

	code, out, errs := sim(t, "--scenario", pass, "--definition", def)
	if code != 0 {
		t.Fatalf("pass: exit %d, stderr %s", code, errs)
	}
	var rep struct {
		Runs []struct{ Status string }
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil || len(rep.Runs) != 1 || rep.Runs[0].Status != "completed" {
		t.Fatalf("stdout is not one report: %v %s", err, out)
	}
	if !strings.Contains(errs, "pass run 1: pass completed") {
		t.Errorf("stderr = %q", errs)
	}

	code, _, errs = sim(t, "--scenario", fail, "--definition", def)
	if code != 1 || !strings.Contains(errs, "FAIL") {
		t.Errorf("fail: exit %d, stderr %s", code, errs)
	}
}

func TestSimulateDirectoryIsAnArray(t *testing.T) {
	dir := t.TempDir()
	sd := filepath.Join(dir, "s")
	_ = os.Mkdir(sd, 0o755)
	def := write(t, dir, "def.json", defJSON)
	write(t, sd, "a.yaml", scn("a", "expect:\n  status: completed\n", answerF, approve))
	write(t, sd, "b.yaml", scn("b", "expect:\n  status: waiting\n", answerF))
	write(t, sd, "notes.txt", "not a scenario")
	code, out, errs := sim(t, "--scenario", sd, "--definition", def)
	if code != 0 {
		t.Fatalf("exit %d, stderr %s", code, errs)
	}
	var reps []struct{ Scenario string }
	if err := json.Unmarshal([]byte(out), &reps); err != nil || len(reps) != 2 || reps[0].Scenario != "a" || reps[1].Scenario != "b" {
		t.Fatalf("want [a b], got %v %s", err, out)
	}
	// One failing scenario fails the directory.
	write(t, sd, "c.yaml", scn("c", "expect:\n  status: failed\n", answerF, approve))
	if code, _, _ := sim(t, "--scenario", sd, "--definition", def); code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
}

func TestSimulateUsageErrorsExit2(t *testing.T) {
	dir := t.TempDir()
	def := write(t, dir, "def.json", defJSON)
	ok := write(t, dir, "ok.yaml", scn("ok", "", answerF, approve))
	bad := write(t, dir, "bad.yaml", "name: x\nbogus: 1\n")
	typo := write(t, dir, "typo.json", `{"id":"fetcher","model":"m","packs":["fecth"]}`)
	other := write(t, dir, "other.json", `{"id":"other","model":"m"}`)

	cases := []struct {
		name string
		args []string
		want string
	}{
		{"no scenario", nil, "--scenario is required"},
		{"missing file", []string{"--scenario", filepath.Join(dir, "nope.yaml")}, "no such file"},
		{"parse error", []string{"--scenario", bad}, "bogus"},
		{"no definition", []string{"--scenario", ok}, "--definition"},
		{"wrong definition", []string{"--scenario", ok, "--definition", other}, `"other"`},
		{"zero runs", []string{"--scenario", ok, "--definition", def, "--runs", "0"}, "--runs"},
		{"unknown pack", []string{"--scenario", ok, "--definition", typo}, `"fecth"`},
		{"bad policy", []string{"--scenario", ok, "--definition", def, "--policy", bad}, "not valid JSON"},
	}
	for _, c := range cases {
		code, out, errs := sim(t, c.args...)
		if code != 2 || !strings.Contains(errs, c.want) || out != "" {
			t.Errorf("%s: exit %d, stdout %q, stderr %q (want 2 and %q)", c.name, code, out, errs, c.want)
		}
	}
}

func TestSimulateInlineDefinitionNeedsNoFlag(t *testing.T) {
	dir := t.TempDir()
	y := "name: inline\ndefinition: " + defJSON + "\ninput: go\nllm:\n" + script + answerF + approve + "expect:\n  status: completed\n"
	if code, _, errs := sim(t, "--scenario", write(t, dir, "i.yaml", y)); code != 0 {
		t.Fatalf("exit %d, stderr %s", code, errs)
	}
}

func TestSimulateRunsAreIdenticalAndOutWritesAFile(t *testing.T) {
	dir := t.TempDir()
	def := write(t, dir, "def.json", defJSON)
	sc := write(t, dir, "s.yaml", scn("r", "expect:\n  status: completed\n", answerF, approve))
	outFile := filepath.Join(dir, "report.json")
	code, out, errs := sim(t, "--scenario", sc, "--definition", def, "--runs", "2", "--out", outFile)
	if code != 0 || out != "" {
		t.Fatalf("exit %d, stdout %q, stderr %s", code, out, errs)
	}
	raw, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	var rep struct {
		Runs []map[string]any
	}
	if err := json.Unmarshal(raw, &rep); err != nil || len(rep.Runs) != 2 {
		t.Fatalf("want 2 runs: %v", err)
	}
	for _, r := range rep.Runs {
		delete(r, "run")
		delete(r, "duration") // wall time is the one thing that may differ
	}
	a, _ := json.Marshal(rep.Runs[0])
	b, _ := json.Marshal(rep.Runs[1])
	if string(a) != string(b) {
		t.Errorf("runs differ:\n%s\n%s", a, b)
	}
}

// A workflow is found by id in --definitions, its code read from the file it
// names, and its stages and output checked.
func TestSimulateWorkflowFromDefinitionsDir(t *testing.T) {
	dir := t.TempDir()
	defs := filepath.Join(dir, "defs")
	_ = os.Mkdir(defs, 0o755)
	write(t, defs, "pager.js", "stage(\"one\");\nstage(\"two\");\nreturn { n: input.n * 2 };\n")
	write(t, defs, "pager.json", `{"id":"pager","kind":"workflow","code_file":"pager.js"}`)
	write(t, defs, "other.json", `{"id":"clerk","model":"m"}`)
	write(t, defs, "broken.json", `{"nonsense":`)
	good := write(t, dir, "good.yaml", "name: wf\nworkflow: pager@3\ninput: { n: 21 }\nexpect:\n  status: completed\n  stages: [one, two]\n  output: { n: 42 }\n")
	bad := write(t, dir, "bad.yaml", "name: wf-bad\nworkflow: pager\ninput: { n: 1 }\nexpect:\n  stages: [two, one]\n")

	code, out, errs := sim(t, "--scenario", good, "--definitions", defs)
	if code != 0 {
		t.Fatalf("exit %d, stderr %s", code, errs)
	}
	var rep struct {
		Runs []struct {
			Stages []string
			Output json.RawMessage
		}
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil || len(rep.Runs) != 1 || len(rep.Runs[0].Stages) != 2 || !strings.Contains(strings.Join(strings.Fields(string(rep.Runs[0].Output)), ""), `{"n":42}`) {
		t.Fatalf("report: %v %s", err, out)
	}
	if code, _, errs = sim(t, "--scenario", bad, "--definitions", defs); code != 1 || !strings.Contains(errs, "failed stages") {
		t.Errorf("wrong stage order: exit %d, stderr %s", code, errs)
	}

	// Naming an agent that is a workflow is a file to fix, not a broken simulator.
	mismatch := write(t, dir, "mismatch.yaml", "name: m\nagent: pager\ninput: hi\nllm:\n  - text: x\n")
	if code, _, errs = sim(t, "--scenario", mismatch, "--definitions", defs); code != 2 {
		t.Errorf("kind mismatch: exit %d, stderr %s", code, errs)
	}
	missing := write(t, dir, "missing.yaml", "name: m\nworkflow: ghost\ninput: 1\n")
	if code, _, errs = sim(t, "--scenario", missing, "--definitions", defs); code != 2 || !strings.Contains(errs, "broken.json") {
		t.Errorf("unknown workflow: exit %d, stderr %s", code, errs)
	}
}

// --definitions also holds the agents a workflow calls: one is run with its
// own definition and the scenario's model replies, one with an output schema
// judges the stub that stands in for it.
func TestSimulateWorkflowRunsItsAgentsFromDefinitionsDir(t *testing.T) {
	dir := t.TempDir()
	defs := filepath.Join(dir, "defs")
	_ = os.Mkdir(defs, 0o755)
	write(t, defs, "flow.json", `{"id":"flow","kind":"workflow","agents":["clerk","scorer"],"code":"const a = agent('clerk', 'hello'); let c = null; try { agent('scorer', 'x'); } catch (e) { c = e.message; } return { a, c };"}`)
	write(t, defs, "clerk.json", `{"id":"clerk","model":"m"}`)
	write(t, defs, "scorer.json", `{"id":"scorer","model":"m","output_schema":{"type":"object","properties":{"total":{"type":"number"}},"required":["total"]}}`)
	ok := write(t, dir, "ok.yaml", `name: agents
workflow: flow
input: null
agents:
  clerk: { llm: [ { script: 'answer("hi there")' } ] }
  scorer: { returns: { total: "no" } }
expect:
  status: completed
  agents: [ { name: clerk, status: completed }, { name: scorer, count: 1 } ]
`)
	code, out, errs := sim(t, "--scenario", ok, "--definitions", defs)
	if code != 0 {
		t.Fatalf("exit %d, stderr %s", code, errs)
	}
	var rep struct {
		Runs []struct {
			Output json.RawMessage
			Agents []struct{ Name, Source, Status string }
		}
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil || len(rep.Runs[0].Agents) != 2 || rep.Runs[0].Agents[0].Source != "simulated" ||
		!strings.Contains(string(rep.Runs[0].Output), "output schema") {
		t.Fatalf("report: %v %s", err, out)
	}

	// Run an agent the directory does not hold: a file to fix (exit 2).
	write(t, defs, "flow2.json", `{"id":"flow2","kind":"workflow","agents":["ghost"],"code":"return agent('ghost', 'x');"}`)
	bad := write(t, dir, "bad.yaml", "name: g\nworkflow: flow2\ninput: null\nagents:\n  ghost: { llm: [ { text: hi } ] }\n")
	if code, _, errs = sim(t, "--scenario", bad, "--definitions", defs); code != 2 || !strings.Contains(errs, "ghost") {
		t.Errorf("unknown agent definition: exit %d, stderr %s", code, errs)
	}
	// A name the workflow does not declare is a file to fix too.
	typo := write(t, dir, "typo.yaml", "name: t\nworkflow: flow\ninput: null\nagents:\n  clerc: { returns: x }\n")
	if code, _, errs = sim(t, "--scenario", typo, "--definitions", defs); code != 2 || !strings.Contains(errs, "clerc") {
		t.Errorf("misspelt agent: exit %d, stderr %s", code, errs)
	}
}

// A shadow scenario reads production, which this command has no tenant,
// sources or budget for: it is refused as a usage error, before anything runs.
func TestSimulateRefusesAShadowScenarioWithUsageCode(t *testing.T) {
	dir := t.TempDir()
	def := write(t, dir, "def.json", defJSON)
	sc := write(t, dir, "shadow.yaml", "name: s\nagent: fetcher\ninput: go\nshadow: {}\n")
	code, out, errs := sim(t, "--scenario", sc, "--definition", def)
	if code != 2 || out != "" || !strings.Contains(errs, "/v1/shadow-runs") {
		t.Errorf("exit %d, stdout %q, stderr %q; want 2 pointing to /v1/shadow-runs", code, out, errs)
	}
}
