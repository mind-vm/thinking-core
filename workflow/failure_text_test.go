package workflow

import (
	"fmt"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/scenario"
)

// The workflow library runs under a name so its frames stay out of call
// sites; an uncaught error from it must not carry that name into the text a
// person reads.
var libraryFailures = map[string]string{
	"ms":           `ms("bogus");`,
	"agent":        `agent("thinker", "go");`,
	"all options":  `all([() => agent("thinker", "go")], 7);`,
	"race options": `race([() => agent("thinker", "go")], 7);`,
}

func TestFailureText_SimulationHasNoLibraryFrames(t *testing.T) {
	for name, code := range libraryFailures {
		t.Run(name, func(t *testing.T) {
			sc, err := scenarioOf(code + " return 1;")
			if err != nil {
				t.Fatal(err)
			}
			res := newSimRig(t).one(sc, draftOf(t, sc), "")
			if res.Status != scenario.StatusFailed || res.Failure == "" {
				t.Fatalf("status %s failure %q", res.Status, res.Failure)
			}
			if strings.Contains(res.Failure, "workflow:lib") {
				t.Errorf("failure names the library: %q", res.Failure)
			}
		})
	}
}

func TestFailureText_EngineHasNoLibraryFrames(t *testing.T) {
	for name, code := range map[string]string{"ms": libraryFailures["ms"], "all options": `all([() => crm.lookup("1")], 7);`} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, nil)
			id := "libfail-" + strings.ReplaceAll(name, " ", "-")
			r.defineWorkflow(id, code+" return 1;", "crm.lookup")
			r.run()
			ag := r.startInstance(id, `null`)
			eventually(t, "the instance to fail", wait, func() bool { return r.agent(ag.ID).Status == StatusFailed })
			got := r.agent(ag.ID).Failure
			if got == "" || strings.Contains(got, "workflow:lib") {
				t.Errorf("failure = %q", got)
			}
			for _, ev := range r.eventTypes(ag.ID, "status") {
				if s := fmt.Sprint(ev); strings.Contains(s, "workflow:lib") {
					t.Errorf("status event names the library: %s", s)
				}
			}
		})
	}
}
