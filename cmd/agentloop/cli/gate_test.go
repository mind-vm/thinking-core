package cli

import (
	"context"
	"github.com/mind-vm/thinking-core/ext"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
)

// gatedSandbox builds what a CLI run builds: the capabilities for o, the
// gate o.gateFor wires, and a policy with o's grants.
func gatedSandbox(t *testing.T, o *options, grants sandbox.GrantStore) (*sandbox.Sandbox, string) {
	t.Helper()
	if _, err := exec.LookPath("true"); err != nil {
		t.Skip("these run `true`")
	}
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })

	p, _ := prompterFor(t, o.approval, "")
	b := &agentloop.DefaultSandboxBuilder{
		Capabilities: buildCapabilities(o, nil, p.questions(), root, &ext.ChangeWatch{}, nil),
		Gate:         o.gateFor(p, grants),
	}
	sb, cleanup, err := b.Build(context.Background(), agentloop.Session{ID: "s1"}, agentloop.Scope{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	sb.SetPolicy(o.policy())
	return sb, dir
}

const writeThenList = `try { writeFile("x.txt", "y") } catch (e) { log(e.message) } try { log(exec(["true"]).code) } catch (e) { log(e.message) }`

// Under --approve deny nobody is asked, so the model reads the policy's own
// refusal rather than a decline it did not earn.
func TestDenyModeReachesTheModelWithThePoliciesRefusal(t *testing.T) {
	sb, dir := gatedSandbox(t, &options{approval: approvalDeny, noNetwork: true}, sandbox.NewMemoryGrants())
	logs, _, err := sb.ExecuteTurn(writeThenList, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs, "writeFile is not permitted in this run, so no file was changed") {
		t.Errorf("the refusal never reached the script: %q", logs)
	}
	if !strings.Contains(logs, "exec is not permitted in this run") {
		t.Errorf("exec was not refused with the policy's reason: %q", logs)
	}
	if _, err := os.Stat(filepath.Join(dir, "x.txt")); err == nil {
		t.Error("a denied write happened")
	}
}

// Under auto the prompter says yes, the call runs, and the approval is
// recorded in the grant store like a person's would be.
func TestAutoModeApprovesAndRecordsTheGrant(t *testing.T) {
	grants := sandbox.NewMemoryGrants()
	sb, dir := gatedSandbox(t, &options{approval: approvalAuto, noNetwork: true}, grants)
	// Approvals suspend, and the resolver the CLI installs answers them.
	p, _ := prompterFor(t, approvalAuto, "")
	execResolving(t, sb, cliResolver(p), writeThenList)
	if _, err := os.Stat(filepath.Join(dir, "x.txt")); err != nil {
		t.Errorf("an approved write did not happen: %v", err)
	}
	for _, k := range []sandbox.GrantKey{
		{Session: "s1", Func: "workspace.write", Key: "x.txt"},
		{Session: "s1", Func: "exec", Key: "true"},
	} {
		if ok, _ := grants.Granted(context.Background(), k); !ok {
			t.Errorf("no grant recorded for %+v", k)
		}
	}
}

// --allow-exec still means what it did: the listed command runs without
// anyone being asked, and the write beside it is refused.
func TestAllowExecRunsWithoutAskingWhileWritesAreRefused(t *testing.T) {
	sb, dir := gatedSandbox(t, &options{approval: approvalDeny, noNetwork: true, execNames: []string{"true"}}, sandbox.NewMemoryGrants())
	logs, _, err := sb.ExecuteTurn(writeThenList, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs, "no file was changed") || !strings.HasSuffix(strings.TrimSpace(logs), "0") {
		t.Errorf("logs = %q", logs)
	}
	if _, err := os.Stat(filepath.Join(dir, "x.txt")); err == nil {
		t.Error("a denied write happened")
	}
}

// A person's "no" at the prompt is a catchable refusal in the script, and the
// write does not happen; the script's earlier calls are not repeated.
func TestPromptDenialIsCaughtByTheScript(t *testing.T) {
	sb, dir := gatedSandbox(t, &options{approval: approvalPrompt, noNetwork: true}, sandbox.NewMemoryGrants())
	p, _ := prompterFor(t, approvalPrompt, "n\n")
	logs := execResolving(t, sb, cliResolver(p), `try { writeFile("x.txt", "y") } catch (e) { log("caught: " + e.message) }`)
	if !strings.Contains(logs, "caught:") {
		t.Errorf("the script never saw the refusal: %q", logs)
	}
	if _, err := os.Stat(filepath.Join(dir, "x.txt")); err == nil {
		t.Error("a refused write happened")
	}
}
