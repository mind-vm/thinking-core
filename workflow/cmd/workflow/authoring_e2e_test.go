//go:build !windows

package main_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/workflow/internal/fakellm"
)

// TestAuthoringCLI walks a case with the real binary: two authors over the
// API, the person's side (read, confirm, publish, decline) over the CLI as the
// tenant's administrator.
func TestAuthoringCLI(t *testing.T) {
	st := newStackOn(t, "", "", fakellm.NewByModel(t, nil))
	base := st.server()
	st.worker(nil)

	token := func(name, roles string) string {
		t.Helper()
		out := st.run("principal", "create", "--tenant", st.tenant, "--name", name, "--roles", roles)
		for _, l := range strings.Split(out, "\n") {
			if v, ok := strings.CutPrefix(l, "token="); ok {
				return v
			}
		}
		t.Fatalf("principal create printed no token: %q", out)
		return ""
	}
	alice, bob := token("alice", "author,simulator"), token("bob", "author,simulator")
	as := func(tok, method, path string, body, out any) int {
		t.Helper()
		var rd *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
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
	schema := map[string]any{"type": "object", "required": []string{"n"}, "properties": map[string]any{"n": map[string]any{"type": "number"}}}
	if code := st.api(base, "PUT", "/v1/definitions/klassifizieren", map[string]any{"model": "m", "output_schema": schema}, nil); code != 201 {
		t.Fatalf("PUT agent = %d", code)
	}
	const baseCode = "const k = agent(\"klassifizieren\", { n: input.n });\nstage(\"a\");\nif (when(\"gross\", k.n > 20)) return { s: \"gross\" };\nstage(\"b\");\nreturn { s: \"klein\" };\n"
	if code := st.api(base, "PUT", "/v1/definitions/wf", map[string]any{"kind": "workflow", "code": baseCode, "agents": []string{"klassifizieren"}}, nil); code != 201 {
		t.Fatalf("PUT wf = %d", code)
	}

	var c struct {
		ID           string `json:"id"`
		Status       string `json:"status"`
		CriteriaHash string `json:"criteria_hash"`
	}
	if code := as(alice, "POST", "/v1/authoring/cases", map[string]any{"definition_id": "wf", "intent": "large above 10",
		"criteria": []string{"large above 10", "boundary at 10"}}, &c); code != 201 {
		t.Fatalf("open = %d", code)
	}

	// show prints what a person reads, with the hash to confirm.
	var shown struct {
		ID           string `json:"id"`
		CriteriaHash string `json:"criteria_hash"`
		Status       string `json:"status"`
	}
	if err := json.Unmarshal([]byte(st.run("case", "show", "--tenant", st.tenant, "--case", c.ID)), &shown); err != nil || shown.CriteriaHash != c.CriteriaHash || shown.Status != "criteria" {
		t.Fatalf("case show = %+v %v", shown, err)
	}
	if !strings.Contains(st.run("case", "list", "--tenant", st.tenant, "--status", "criteria"), c.ID) {
		t.Error("case list does not show the case")
	}
	// Confirming a hash that is not the one read is refused, and says why.
	if _, errs, err := st.runBin(st.realBin, "case", "confirm", "--tenant", st.tenant, "--case", c.ID, "--hash", "deadbeef"); err == nil || !strings.Contains(errs, "criteria changed") {
		t.Errorf("confirm of a wrong hash: %v %q", err, errs)
	}
	if _, errs, err := st.runBin(st.realBin, "case", "confirm", "--tenant", st.tenant, "--case", c.ID); err == nil || !strings.Contains(errs, "usage: workflow case") {
		t.Errorf("confirm without a hash: %v %q", err, errs)
	}
	if out := st.run("case", "confirm", "--tenant", st.tenant, "--case", c.ID, "--hash", c.CriteriaHash); !strings.Contains(out, `"status": "confirmed"`) || !strings.Contains(out, `"confirmed_by": "cli"`) {
		t.Fatalf("confirm: %s", out)
	}

	yaml := func(name string, n int, want string, crit string) string {
		return fmt.Sprintf("name: %s\nworkflow: wf\ninput: { n: %d }\nagents:\n  klassifizieren: { returns: { n: %d } }\nexpect:\n  status: completed\n  output: { s: %s }\ncriteria: [%s]\n", name, n, n, want, crit)
	}
	for _, s := range []string{yaml("gross", 11, "gross", "K1"), yaml("grenze", 10, "klein", "K2"), yaml("klein", 5, "klein", "")} {
		if code := as(bob, "POST", "/v1/authoring/cases/"+c.ID+"/scenarios", map[string]any{"scenario_yaml": s}, nil); code != 201 {
			t.Fatalf("scenario = %d", code)
		}
	}
	draft := map[string]any{"kind": "workflow", "code": strings.Replace(baseCode, "> 20", "> 10", 1), "agents": []string{"klassifizieren"}}
	var p struct {
		ID string `json:"id"`
	}
	if code := as(alice, "POST", "/v1/authoring/cases/"+c.ID+"/proposals", map[string]any{"draft": draft}, &p); code != 201 {
		t.Fatalf("propose = %d", code)
	}

	var text string
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		text = st.run("proposal", "show", "--tenant", st.tenant, "--proposal", p.ID, "--text")
		if !strings.Contains(text, "CHECKING") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the check never finished")
		}
	}
	for _, want := range []string{"READY", "Criteria", "K1 covered", "Scenarios", "gross (bob, passed)", "Diff", "alice"} {
		if !strings.Contains(text, want) {
			t.Errorf("--text lacks %q:\n%s", want, text)
		}
	}
	if m := st.run("proposal", "show", "--tenant", st.tenant, "--proposal", p.ID, "--format", "mermaid"); !strings.Contains(m, "flowchart") {
		t.Errorf("mermaid = %.80q", m)
	}
	var rv struct {
		Proposal struct{ Status string } `json:"proposal"`
		Diff     string                  `json:"diff"`
	}
	if err := json.Unmarshal([]byte(st.run("proposal", "show", "--tenant", st.tenant, "--proposal", p.ID)), &rv); err != nil || rv.Proposal.Status != "ready" || rv.Diff == "" {
		t.Fatalf("show json = %+v %v", rv, err)
	}
	var list struct {
		Proposals []struct{ ID string } `json:"proposals"`
	}
	for _, args := range [][]string{{"--case", c.ID}, {}} {
		if err := json.Unmarshal([]byte(st.run(append([]string{"proposal", "list", "--tenant", st.tenant}, args...)...)), &list); err != nil || len(list.Proposals) != 1 || list.Proposals[0].ID != p.ID {
			t.Fatalf("proposal list %v = %+v %v", args, list, err)
		}
	}

	if _, errs, err := st.runBin(st.realBin, "proposal", "decline", "--tenant", st.tenant, "--proposal", p.ID); err == nil || !strings.Contains(errs, "usage: workflow proposal") {
		t.Errorf("decline without a reason: %v %q", err, errs)
	}
	if out := st.run("proposal", "publish", "--tenant", st.tenant, "--proposal", p.ID); !strings.Contains(out, `"status": "published"`) || !strings.Contains(out, `"published_version": 2`) {
		t.Fatalf("publish: %s", out)
	}
	if _, errs, err := st.runBin(st.realBin, "proposal", "decline", "--tenant", st.tenant, "--proposal", p.ID, "--reason", "late"); err == nil || !strings.Contains(errs, "published") {
		t.Errorf("decline of a published proposal: %v %q", err, errs)
	}
	if out := st.run("case", "close", "--tenant", st.tenant, "--case", c.ID); !strings.Contains(out, `"status": "closed"`) {
		t.Errorf("close: %s", out)
	}
}
