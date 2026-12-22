package ext_test

import (
	"context"
	"testing"

	"github.com/mind-vm/thinking-core/browser"
	"github.com/mind-vm/thinking-core/projectctx"
	"github.com/mind-vm/thinking-core/sandbox"
)

// TestShadowStanceOfBuiltinPacks pins the audit of which built-in Read and
// External functions may run for real in a shadow run. Only fetch does: one GET
// the run's own host list bounds. Everything else is simulated until a host
// declares it (sandbox.DeclareShadow), because each of them either has a
// backend this repository cannot vouch for, shares state with simulated
// writes, or leaves a trace on the real system. A new Read or External function
// fails here until someone decides, which is the point: the default must
// never become "real" by omission.
func TestShadowStanceOfBuiltinPacks(t *testing.T) {
	vision := func(context.Context, []byte, string) (string, error) { return "x", nil }
	packs := append(everyPack(t),
		browser.Pack(context.Background(), nil, vision),
		projectctx.Packs([]projectctx.Doc{{Name: "AGENTS.md", Content: "x"}})[0])

	// true: declares Shadow. The reasons are in the audit table of ADR-0032.
	want := map[string]bool{
		"fetch": true,
		// Any method, so not a GET.
		"http": false,
		// Pure Simulate answers identically; real adds nothing.
		"help": false, "skillList": false, "skillGet": false,
		"projectList": false, "projectGet": false,
		// One tree shared with simulated writes.
		"readFile": false, "readFiles": false, "listDir": false, "glob": false, "grep": false,
		// The backend audits reads; a secret in a report is a leak.
		"secret": false,
		// Backend unknown here; the host declares with DeclareShadow.
		"documentSearch": false, "stores.list": false, "stores.read": false,
		"mcp.gh.ping": false, "mcp.gh.create_issue": false,
		// Pages opened by External calls are never real; mark/unmark change the
		// DOM; ask/askMarks spend on a vision model.
		"browser.goto": false, "browser.click": false, "browser.type": false,
		"browser.waitVisible": false, "browser.waitReady": false, "browser.text": false,
		"browser.value": false, "browser.mark": false, "browser.unmark": false,
		"browser.ask": false, "browser.askMarks": false, "browser.eval": false,
		"browser.scroll": false, "browser.clickMark": false, "browser.typeMark": false,
		// Other External or Read functions of the packs above.
		"sendEmail": false, "exec": false,
	}

	var all []sandbox.FuncSpec
	seen := map[string]bool{}
	for _, sp := range sandbox.New(packs...).Specs() {
		all = append(all, sp)
		seen[sp.Name] = true
		w, listed := want[sp.Name]
		switch sp.Class {
		case sandbox.Read, sandbox.External:
			if !listed {
				t.Errorf("%s (%s) is not in the audit table: decide its shadow stance", sp.Name, sp.Class)
				continue
			}
			if (sp.Shadow != "") != w {
				t.Errorf("%s: Shadow declared = %v, want %v", sp.Name, sp.Shadow != "", w)
			}
		default:
			if sp.Shadow != "" {
				t.Errorf("%s: %s must not declare Shadow", sp.Name, sp.Class)
			}
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("%s is in the audit table but no pack binds it; the table has drifted", name)
		}
	}
	if gaps := sandbox.ShadowGaps(all); gaps != nil {
		t.Errorf("shadow declarations that cannot hold: %v", gaps)
	}
	if !want["fetch"] {
		t.Fatal("the table must keep fetch as the one declared function")
	}
}
