//go:build !windows

package main_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

// TestDiagramEditCLI_Online drives the diagram edit and the case commands
// against the database with the binary that has the example's host: the CLI
// edits as the administrator "cli", two principals take the steps that are
// not an editor's, and "cli", which edited and proposed, publishes nothing of it.
func TestDiagramEditCLI_Online(t *testing.T) {
	st := newStackOn(t, "", "", fakellm.NewByModel(t, nil))
	// The example's own binary: it has the host functions and allows a proposal
	// to name them, which the stock binary and the counting one do not.
	exBin := filepath.Join(t.TempDir(), "rechnungsfreigabe")
	goBuild(t, exBin, "../../examples/rechnungsfreigabe/cmd/rechnungsfreigabe")
	for _, n := range []string{"klassifizieren", "anschreiben", "rechnungsfreigabe"} {
		if out := mustRun(st, exBin, "definition", "put", "--tenant", st.tenant, "--file", filepath.Join(exampleDir, n+".json")); !strings.Contains(out, "version 1") {
			t.Fatalf("definition put %s: %q", n, out)
		}
	}
	token := func(name, roles string) string {
		t.Helper()
		out := mustRun(st, exBin, "principal", "create", "--tenant", st.tenant, "--name", name, "--roles", roles)
		for _, l := range strings.Split(out, "\n") {
			if v, ok := strings.CutPrefix(l, "token="); ok {
				return v
			}
		}
		t.Fatalf("principal create printed no token: %q", out)
		return ""
	}
	bob, sven := token("bob", "publisher"), token("sven", "author,simulator")
	_ = token("fiona", "finance")

	srv := start(t, st.env, exBin, "serve", "--role=all", "--listen", "127.0.0.1:0", "--migrate=false")
	st.procs = append(st.procs, srv)
	base := "http://" + strings.TrimPrefix(srv.waitLine("listening on "), "listening on ")
	as := func(tok, method, path string, body, out any) int {
		t.Helper()
		var rd *bytes.Reader
		b, _ := json.Marshal(body)
		if body != nil {
			rd = bytes.NewReader(b)
		} else {
			rd = bytes.NewReader(nil)
		}
		req, _ := http.NewRequest(method, base+path, rd)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if out != nil {
			_ = json.NewDecoder(resp.Body).Decode(out)
		}
		return resp.StatusCode
	}
	// cli runs a command and returns its exit code with both streams.
	cli := func(args ...string) (int, string, string) {
		t.Helper()
		cmd := exec.Command(exBin, args...)
		cmd.Env = append(os.Environ(), st.env...)
		var o, e bytes.Buffer
		cmd.Stdout, cmd.Stderr = &o, &e
		err := cmd.Run()
		code := 0
		if err != nil {
			ee, ok := err.(*exec.ExitError)
			if !ok {
				t.Fatalf("%v: %v", args, err)
			}
			code = ee.ExitCode()
		}
		return code, o.String(), e.String()
	}

	var shown struct {
		Meta struct {
			CodeHash string `json:"code_hash"`
		} `json:"meta"`
	}
	dj, errs, err := st.runBin(exBin, "diagram", "--tenant", st.tenant, "--definition", "rechnungsfreigabe", "--version", "1")
	if err != nil || json.Unmarshal([]byte(dj), &shown) != nil || shown.Meta.CodeHash == "" {
		t.Fatalf("diagram: %v %s", err, errs)
	}
	edits := filepath.Join(exampleDir, "edits", "mahnfrist_45d.json")
	edit := func(extra ...string) (int, string, string) {
		return cli(append([]string{"diagram", "edit", "--tenant", st.tenant, "--edits", edits}, extra...)...)
	}
	edge := []string{"--definition", "rechnungsfreigabe", "--version", "1", "--code-hash", shown.Meta.CodeHash}

	// Usage: the two modes exclude each other, and an edit names what it read.
	if code, _, errs := edit("--file", filepath.Join(exampleDir, "rechnungsfreigabe.json")); code != 2 || !strings.Contains(errs, "--file (offline) and --tenant (database) exclude each other") {
		t.Errorf("--file with --tenant: exit %d %q", code, errs)
	}
	if code, _, errs := edit("--definition", "rechnungsfreigabe", "--version", "1"); code != 2 || !strings.Contains(errs, "--code-hash is required") {
		t.Errorf("no --code-hash: exit %d %q", code, errs)
	}

	// Refusals: a stale hash is the engine's, an unknown node is the edit's own,
	// both exit 1 with the words.
	if code, _, errs := edit("--definition", "rechnungsfreigabe", "--version", "1", "--code-hash", "deadbeef"); code != 1 || !strings.Contains(errs, "refused:") {
		t.Errorf("stale hash: exit %d %q", code, errs)
	} else {
		t.Logf("stale hash: %s", strings.TrimSpace(errs))
	}
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte(`[{"op":"set_deadline","node":"zahlung/wait:signal gibtsnicht","value":"45d"}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, errs := cli(append([]string{"diagram", "edit", "--tenant", st.tenant, "--edits", bad}, edge...)...)
	if code != 1 || !strings.Contains(errs, "refused: edit 0, node \"zahlung/wait:signal gibtsnicht\": ") {
		t.Fatalf("unknown node: exit %d %q", code, errs)
	}
	t.Logf("unknown node: %s", strings.TrimSpace(errs))

	code, out, errs := edit(append([]string{"--idempotency-key", "k1"}, edge...)...)
	if code != 0 {
		t.Fatalf("edit: exit %d %s", code, errs)
	}
	t.Logf("edit:\n%s", out)
	field := func(key string) string {
		m := regexp.MustCompile(`(?m)^` + key + `=(.*)$`).FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("no %s= in %q", key, out)
		}
		return m[1]
	}
	caseID, editHash := field("case"), field("code_hash")
	for _, want := range []string{"edit=", "step: set_deadline zahlung/wait:signal zahlungseingang", "next: "} {
		if !strings.Contains(out, want) {
			t.Errorf("edit output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "proposal=") {
		t.Errorf("a case with nothing confirmed was proposed at once:\n%s", out)
	}

	// A retry with the key gets the same case back instead of a second one.
	if code, again, errs := edit(append([]string{"--idempotency-key", "k1"}, edge...)...); code != 0 || field("case") != regexp.MustCompile(`(?m)^case=(.*)$`).FindStringSubmatch(again)[1] {
		t.Errorf("retry with the key: exit %d %q\n%s", code, errs, again)
	}

	// Not yet confirmed: the engine says so, and exit 1 carries it.
	code, _, errs = cli("case", "propose-edits", "--tenant", st.tenant, "--case", caseID)
	if code != 1 || !strings.Contains(errs, "workflow: ") {
		t.Errorf("propose before confirmation: exit %d %q", code, errs)
	}
	t.Logf("propose before confirmation: %s", strings.TrimSpace(errs))
	// An unknown case is not found; a flag of another subcommand is a usage error.
	if code, _, errs := cli("case", "propose-edits", "--tenant", st.tenant, "--case", "00000000-0000-4000-8000-000000000000"); code != 1 || !strings.Contains(errs, "refused: workflow: not found") {
		t.Errorf("propose-edits of an unknown case: exit %d %q", code, errs)
	}
	if code, _, errs := cli("case", "propose-edits", "--tenant", st.tenant, "--case", caseID, "--scenario", "x"); code != 2 || !strings.Contains(errs, "flag provided but not defined: -scenario") {
		t.Errorf("propose-edits with --scenario: exit %d %q", code, errs)
	}
	if code, _, errs := cli("case", "withdraw", "--tenant", st.tenant, "--case", caseID, "--scenario", "x", "--code-hash", "h"); code != 2 || !strings.Contains(errs, "flag provided but not defined: -code-hash") {
		t.Errorf("withdraw with --code-hash: exit %d %q", code, errs)
	}
	// The pack list says where a bad name came from.
	if code, _, errs := cli("case", "propose-edits", "--tenant", st.tenant, "--case", caseID, "--authoring-packs", "nope"); code != 3 || !strings.Contains(errs, `--authoring-packs: "nope" is not a capability or effect a workflow can use in this binary`) {
		t.Errorf("bad flag packs: exit %d %q", code, errs)
	}
	envCmd := exec.Command(exBin, "case", "propose-edits", "--tenant", st.tenant, "--case", caseID)
	envCmd.Env = append(append(os.Environ(), st.env...), "WORKFLOW_AUTHORING_PACKS=nope")
	var envErr bytes.Buffer
	envCmd.Stderr = &envErr
	if err := envCmd.Run(); err == nil || !strings.Contains(envErr.String(), `$WORKFLOW_AUTHORING_PACKS: "nope" is not a capability or effect a workflow can use in this binary`) {
		t.Errorf("bad env packs: %v %q", err, envErr.String())
	}
	// Nothing was carried (the base had no case), so there is nothing to withdraw.
	code, _, errs = cli("case", "withdraw", "--tenant", st.tenant, "--case", caseID, "--scenario", "unter_limit")
	if code != 1 {
		t.Errorf("withdraw of a scenario that was not carried: exit %d %q", code, errs)
	}
	t.Logf("withdraw: %s", strings.TrimSpace(errs))
	if code, _, errs := cli("case", "withdraw", "--tenant", st.tenant, "--case", caseID); code != 2 || !strings.Contains(errs, "name the carried scenarios to withdraw with --scenario") {
		t.Errorf("withdraw without a name: exit %d %q", code, errs)
	}

	// The base was put without a case, so the edit's case has no criteria: an
	// author states one, another person confirms it, a third writes a scenario.
	if code := as(sven, "POST", "/v1/authoring/cases/"+caseID+"/criteria", map[string]any{"criteria": []string{"Ohne Zahlung nach der Mahnfrist geht eine Erinnerung hinaus."}}, nil); code != 200 && code != 201 {
		t.Fatalf("add criteria = %d", code)
	}
	var c struct {
		CriteriaHash string `json:"criteria_hash"`
	}
	if err := json.Unmarshal([]byte(mustRun(st, exBin, "case", "show", "--tenant", st.tenant, "--case", caseID)), &c); err != nil || c.CriteriaHash == "" {
		t.Fatalf("case show: %v %+v", err, c)
	}
	var eb map[string]any
	if code := as(bob, "POST", "/v1/authoring/cases/"+caseID+"/criteria/confirm", map[string]any{"hash": c.CriteriaHash}, &eb); code != 200 {
		t.Fatalf("confirm = %d %v", code, eb)
	}
	yaml, err := os.ReadFile(filepath.Join(exampleDir, "scenarios", "unter_limit.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, l := range strings.Split(string(yaml), "\n") {
		if !strings.HasPrefix(l, "criteria:") {
			kept = append(kept, l)
		}
	}
	if code := as(sven, "POST", "/v1/authoring/cases/"+caseID+"/scenarios", map[string]any{"scenario_yaml": strings.Join(kept, "\n")}, nil); code != 201 {
		t.Fatalf("scenario = %d", code)
	}

	// The hash defaults to the latest edit's; a wrong one is refused with both.
	code, _, errs = cli("case", "propose-edits", "--tenant", st.tenant, "--case", caseID, "--code-hash", "deadbeef")
	if code != 1 || !strings.Contains(errs, "holds code with hash "+editHash+", not the deadbeef you read") {
		t.Errorf("propose with a wrong hash: exit %d %q", code, errs)
	}
	code, out, errs = cli("case", "propose-edits", "--tenant", st.tenant, "--case", caseID)
	if code != 0 || !strings.HasPrefix(out, "code_hash="+editHash+"\n") {
		t.Fatalf("propose-edits: exit %d %s\n%s", code, errs, out)
	}
	out = strings.TrimPrefix(out, "code_hash="+editHash+"\n")
	var p struct {
		ID         string `json:"id"`
		ProposedBy string `json:"proposed_by"`
		Status     string `json:"status"`
	}
	if err := json.Unmarshal([]byte(out), &p); err != nil || p.ProposedBy != "cli" || p.ID == "" {
		t.Fatalf("propose-edits printed %q (%v)", out, err)
	}
	t.Logf("propose-edits:\n%s", out)
	for deadline := time.Now().Add(90 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		if !strings.Contains(mustRun(st, exBin, "proposal", "show", "--tenant", st.tenant, "--proposal", p.ID, "--text"), "CHECKING") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the check never finished")
		}
	}
	text := mustRun(st, exBin, "proposal", "show", "--tenant", st.tenant, "--proposal", p.ID, "--text")
	if !strings.Contains(text, `ms("45d")`) {
		t.Errorf("the review does not show the edit:\n%s", text)
	}

	// One scenario does not cover the example: the check blocks, and says why.
	if !strings.Contains(text, "BLOCKED") || !strings.Contains(text, "criterion K1 has no passing scenario") {
		t.Errorf("the check of one scenario is not blocked:\n%s", text)
	}

	// "cli" edited and proposed, so it publishes nothing of this case: the
	// proposer rule answers first (the editor rule of ADR-0037 would too, and is
	// held by the engine's own test). Another publisher is told what is wrong
	// with the proposal instead.
	code, _, errs = cli("proposal", "publish", "--tenant", st.tenant, "--proposal", p.ID)
	if code != 1 || !strings.Contains(errs, "forbidden: cli proposed this; another person publishes it") {
		t.Errorf("publish as cli: exit %d %q", code, errs)
	}
	var pb map[string]any
	if code := as(bob, "POST", "/v1/proposals/"+p.ID+"/publish", nil, &pb); code != 409 || !strings.Contains(pb["error"].(string), "is blocked; only a ready proposal is published") {
		t.Errorf("bob's publish = %d %v", code, pb)
	}
}

// mustRun is stack.run for another binary.
func mustRun(st *stack, bin string, args ...string) string {
	st.t.Helper()
	out, errs, err := st.runBin(bin, args...)
	if err != nil {
		st.t.Fatalf("%v: %v\n%s", args, err, errs)
	}
	return out
}
