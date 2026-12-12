package diagram

import (
	"sort"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
)

// nonPackGlobals is a hand-kept copy of what the sandbox defines outside the
// gate. A new ungated global that is missing from it would be drawn as a pack
// call; a gated function that is in it would be hidden from the diagram. Both
// fail here, against a sandbox built the way the engine builds one: the
// core's default packs, sleep and input.
func TestNonPackGlobalsMatchTheSandbox(t *testing.T) {
	packs := []sandbox.Pack{sandbox.SleepPack(), sandbox.InputPack(sandbox.SuspendForInput())}
	for _, c := range agentloop.DefaultCapabilities(nil, "") {
		if c.Build == nil {
			continue
		}
		ps, err := c.Build(agentloop.BuildContext{})
		if err != nil {
			t.Fatalf("build %s: %v", c.Name, err)
		}
		packs = append(packs, ps...)
	}
	sb := sandbox.New(packs...)

	gated := map[string]bool{}
	for _, sp := range sb.Specs() {
		// The script reaches a function by its Global path when it has one.
		path := sp.Global
		if path == "" {
			path = sp.Name
		}
		gated[strings.SplitN(path, ".", 2)[0]] = true
	}
	v, err := sb.Runtime().RunString(`Object.getOwnPropertyNames(globalThis)`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	if err := sb.Runtime().ExportTo(v, &names); err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	if len(names) < 30 {
		t.Fatalf("read only %d globals: %v", len(names), names)
	}
	for _, n := range names {
		if !gated[n] && !nonPackGlobals[n] {
			t.Errorf("global %q is not gated and not in nonPackGlobals: a call to it would be drawn as a pack call", n)
		}
	}
	for n := range gated {
		// sleep is gated but a workflow builtin, drawn as a wait before the
		// pack rule is reached.
		if nonPackGlobals[n] && n != "sleep" {
			t.Errorf("gated function %q is in nonPackGlobals: its calls would not be drawn", n)
		}
	}
}
