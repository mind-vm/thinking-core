package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/workflow"
)

// A pack the binary cannot run would surface only when a check job fails on a
// worker; serve refuses it at startup, before it touches the database, and
// names it.
func TestServe_UnknownAuthoringPackExitsNamingIt(t *testing.T) {
	t.Setenv(EnvDatabaseURL, "")
	var out, errb bytes.Buffer
	opts := Options{Capabilities: map[string]agentloop.Capability{"mine": {}}}
	code := Run(context.Background(), []string{"serve", "--authoring-packs", "mine,nosuchpack"}, &out, &errb, opts)
	if code == 0 || !strings.Contains(errb.String(), `"nosuchpack"`) {
		t.Errorf("exit %d, stderr %q", code, errb.String())
	}
	if strings.Contains(errb.String(), EnvDatabaseURL) {
		t.Errorf("the check came after the database: %q", errb.String())
	}
	// The environment is the same list.
	t.Setenv(EnvAuthoringPacks, "ghost")
	errb.Reset()
	if code := Run(context.Background(), []string{"serve"}, &out, &errb, opts); code == 0 || !strings.Contains(errb.String(), `"ghost"`) {
		t.Errorf("env: exit %d, stderr %q", code, errb.String())
	}
}

func TestAuthoringFor_FlagThenEnvThenTheBuild(t *testing.T) {
	opts := Options{
		Capabilities: map[string]agentloop.Capability{"markdown": {}},
		Effects:      map[string]workflow.Effect{"mail": {}},
		Authoring:    &workflow.Authoring{Packs: []string{"built-in"}},
	}
	t.Setenv(EnvAuthoringPacks, "")
	if a, err := authoringFor("", false, opts); err != nil || a != opts.Authoring {
		t.Errorf("build's own: %v %v", a, err)
	}
	t.Setenv(EnvAuthoringPacks, "markdown")
	if a, err := authoringFor("", false, opts); err != nil || len(a.Packs) != 1 || a.Packs[0] != "markdown" {
		t.Errorf("env: %+v %v", a, err)
	}
	if a, err := authoringFor("mail, markdown", true, opts); err != nil || len(a.Packs) != 2 {
		t.Errorf("flag over env: %+v %v", a, err)
	}
	// An explicit empty flag opts in with no packs.
	if a, err := authoringFor("", true, opts); err != nil || a == nil || len(a.Packs) != 0 {
		t.Errorf("empty flag: %+v %v", a, err)
	}
	t.Setenv(EnvAuthoringPacks, "")
	if a, err := authoringFor("", false, Options{}); err != nil || a != nil {
		t.Errorf("nothing set: %+v %v", a, err)
	}
}

// The stock binary has no capabilities of its own, but a workflow can still
// use the default ones; ai is not among them.
func TestAuthoringFor_AcceptsTheDefaultCapabilities(t *testing.T) {
	t.Setenv(EnvAuthoringPacks, "")
	if a, err := authoringFor("markdown", true, Options{}); err != nil || len(a.Packs) != 1 {
		t.Errorf("markdown: %+v %v", a, err)
	}
	for _, n := range []string{"ai", "nosuchpack"} {
		if _, err := authoringFor(n, true, Options{}); err == nil || !strings.Contains(err.Error(), n) {
			t.Errorf("%s: %v", n, err)
		}
	}
}

// `signal NAME -` reads the payload from Options.Stdin, not the process's.
func TestSignal_ReadsItsPayloadFromOptionsStdin(t *testing.T) {
	t.Setenv(EnvDatabaseURL, "")
	in := strings.NewReader(`{"x":1}`)
	var out, errb bytes.Buffer
	code := Run(context.Background(), []string{"signal", "--tenant", "t", "--instance", "i", "ping", "-"}, &out, &errb, Options{Stdin: in})
	if in.Len() != 0 {
		t.Errorf("the payload was not read from Options.Stdin (%d bytes left); exit %d, stderr %q", in.Len(), code, errb.String())
	}
}
