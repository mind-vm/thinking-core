package sandbox

import (
	"context"
	"strings"
	"testing"
)

func decide(p DefaultPolicy, name string, class Class, targets ...string) Decision {
	return p.Decide(context.Background(), Call{Name: name, Class: class, Targets: targets})
}

// The zero value is the safe default: everything with a lasting consequence
// asks, and says why in words the model can act on.
func TestDecideZeroPolicyApprovesEverySideEffect(t *testing.T) {
	var p DefaultPolicy
	for _, tc := range []struct {
		name  string
		class Class
		want  string
	}{
		{"writeFile", Write, "no file was changed"},
		{"editFile", Write, "no file was changed"},
		{"exec", Irreversible, "no command can be run"},
		{"sendEmail", Irreversible, "nothing was sent"},
		{"secret", Read, "Finish without the value"},
		{"mcp.gh.create_issue", Irreversible, "was not called"},
		{"somethingNew", Irreversible, "somethingNew is not permitted"},
	} {
		d := decide(p, tc.name, tc.class, "x")
		if d.Verdict != VerdictApprove || !strings.Contains(d.Reason, tc.want) {
			t.Errorf("%s: %+v, want an Approve saying %q", tc.name, d, tc.want)
		}
	}
}

// Reads are deliberately absent from the gate: a prompt per file trains
// people to approve without reading.
func TestDecideReadsAndComputeAreAllowed(t *testing.T) {
	var p DefaultPolicy
	for _, c := range []Class{Read, Compute} {
		for _, name := range []string{"readFile", "grep", "ai", "emitTable", "anythingElse"} {
			if d := decide(p, name, c); d.Verdict != VerdictAllow {
				t.Errorf("%s (%s): %+v", name, c, d)
			}
		}
	}
}

func TestDecideAllowToolsGrantsByName(t *testing.T) {
	p := DefaultPolicy{AllowTools: []string{"writeFile", "sendEmail", "secret", "exec"}}
	for name, class := range map[string]Class{"writeFile": Write, "sendEmail": Irreversible, "secret": Read, "exec": Irreversible} {
		if d := decide(p, name, class, "ls"); d.Verdict != VerdictAllow {
			t.Errorf("%s should be granted: %+v", name, d)
		}
	}
	if d := decide(p, "editFile", Write); d.Verdict == VerdictAllow {
		t.Error("granting writeFile should not grant editFile")
	}
}

// AllowCommands is the difference between "may run the build" and "may run
// anything".
func TestDecideAllowCommands(t *testing.T) {
	p := DefaultPolicy{AllowCommands: []string{"go", "git"}}
	for _, cmd := range []string{"go", "git", "/usr/bin/git"} {
		if d := decide(p, "exec", Irreversible, cmd, cmd+" status"); d.Verdict != VerdictAllow {
			t.Errorf("%s should be allowed: %+v", cmd, d)
		}
	}
	for _, cmd := range []string{"rm", "gofmt", "gopls", "ago", "go2", "GO", ""} {
		if d := decide(p, "exec", Irreversible, cmd, cmd); d.Verdict == VerdictAllow {
			t.Errorf("%q should not be allowed by AllowCommands{go,git}", cmd)
		}
	}
	if d := decide(p, "sendEmail", Irreversible); d.Verdict == VerdictAllow {
		t.Error("AllowCommands should not grant unrelated tools")
	}
	d := decide(DefaultPolicy{AllowCommands: []string{"go", "make"}}, "exec", Irreversible, "sh", "sh -c x")
	if !strings.Contains(d.Reason, `"sh"`) || !strings.Contains(d.Reason, "go, make") {
		t.Errorf("reason %q does not name the command and what is allowed", d.Reason)
	}
}

func TestDecidePrivateAddressesNeedApproval(t *testing.T) {
	var p DefaultPolicy
	for _, u := range []string{
		"http://localhost/x", "http://api.localhost/x", "http://thing.local/x", "http://svc.internal/x",
		"http://127.0.0.1:8080/x", "http://10.0.0.1/x", "http://192.168.1.1/x",
		"http://169.254.169.254/latest/meta-data/", "http://[::1]/x", "http://100.64.0.1/x",
		"http://[::ffff:127.0.0.1]/x", "http://[64:ff9b::a9fe:a9fe]/x", "http://[2002:7f00:1::1]/x",
	} {
		if d := decide(p, "fetch", External, u); d.Verdict != VerdictApprove || !strings.Contains(d.Reason, "public URLs") {
			t.Errorf("%s: %+v", u, d)
		}
	}
	for _, u := range []string{"https://example.com/x", "https://8.8.8.8/x", "https://[2606:4700:4700::1111]/x", "https://100.128.0.1/x"} {
		if d := decide(p, "fetch", External, u); d.Verdict != VerdictAllow {
			t.Errorf("%s should be allowed: %+v", u, d)
		}
	}
	// An unparseable URL counts as private, or a malformed string is the way past.
	for _, u := range []string{"not://a url", "://missing-scheme", "http://"} {
		if d := decide(p, "fetch", External, u); d.Verdict == VerdictAllow {
			t.Errorf("%q should not be allowed", u)
		}
	}
}

func TestDecideAllowlist(t *testing.T) {
	p := DefaultPolicy{URLAllowPrefixes: []string{"https://api.example.com/", "http://127.0.0.1:9200/"}}
	if d := decide(p, "fetch", External, "https://api.example.com/v1/things"); d.Verdict != VerdictAllow {
		t.Errorf("a listed prefix: %+v", d)
	}
	d := decide(p, "fetch", External, "https://other.example.com/")
	if d.Verdict != VerdictApprove || !strings.Contains(d.Reason, "https://api.example.com/") {
		t.Errorf("a URL outside the allowlist: %+v", d)
	}
	// Listing an internal URL is a conscious decision.
	if d := decide(p, "fetch", External, "http://127.0.0.1:9200/_search"); d.Verdict != VerdictAllow {
		t.Errorf("an explicitly listed internal URL: %+v", d)
	}
	if d := decide(DefaultPolicy{AllowPrivateNetworks: true}, "fetch", External, "http://localhost:8080/x"); d.Verdict != VerdictAllow {
		t.Errorf("private networks opted in: %+v", d)
	}
}

// Browser navigation, fetch and http are one door; a call with no URL target
// (a click) has nothing to match.
func TestDecideURLRulesApplyToEveryExternalFunction(t *testing.T) {
	var p DefaultPolicy
	for _, name := range []string{"fetch", "http", "browser.goto"} {
		if d := decide(p, name, External, "http://169.254.169.254/"); d.Verdict == VerdictAllow {
			t.Errorf("%s allowed a link-local address", name)
		}
	}
	if d := decide(DefaultPolicy{URLAllowPrefixes: []string{"https://a/"}}, "browser.click", External); d.Verdict != VerdictAllow {
		t.Errorf("a click has no URL to refuse: %+v", d)
	}
}

func TestDecideMCP(t *testing.T) {
	if d := decide(DefaultPolicy{}, "mcp.gh.search", Read); d.Verdict != VerdictAllow {
		t.Errorf("a read-only tool: %+v", d)
	}
	cases := []struct {
		grants []string
		tool   string
		want   bool
	}{
		{[]string{"mcp.gh.create_issue"}, "mcp.gh.create_issue", true},
		{[]string{"mcp.gh.create_issue"}, "mcp.gh.delete_repo", false},
		{[]string{"mcp.gh.*"}, "mcp.gh.delete_repo", true},
		{[]string{"mcp.gh.*"}, "mcp.ghost.x", false},
		{[]string{"mcp.*"}, "mcp.gh.x", false},
		{[]string{"*"}, "mcp.gh.x", false},
		{[]string{"mcp.gh.*"}, "mcp.gh.a.b", true}, // a tool name may itself contain dots
	}
	for _, c := range cases {
		got := decide(DefaultPolicy{AllowTools: c.grants}, c.tool, Irreversible).Verdict == VerdictAllow
		if got != c.want {
			t.Errorf("AllowTools %v, %s: allowed=%v, want %v", c.grants, c.tool, got, c.want)
		}
	}
}

// A refusal is read by the model, so it never names a knob only the operator
// can turn.
func TestDecideReasonsAreAddressedToTheModel(t *testing.T) {
	for _, d := range []Decision{
		decide(DefaultPolicy{}, "writeFile", Write, "a.go"),
		decide(DefaultPolicy{}, "exec", Irreversible, "sh"),
		decide(DefaultPolicy{}, "fetch", External, "http://127.0.0.1/"),
		decide(DefaultPolicy{URLAllowPrefixes: []string{"https://a/"}}, "fetch", External, "https://b/"),
		decide(DefaultPolicy{}, "mcp.gh.x", Irreversible),
	} {
		for _, operator := range []string{"AllowTools", "Policy", "DefaultPolicy", "AllowCommands"} {
			if strings.Contains(d.Reason, operator) {
				t.Errorf("reason %q is addressed to the operator (%s)", d.Reason, operator)
			}
		}
	}
}
