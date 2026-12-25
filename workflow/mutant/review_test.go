package mutant

import (
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/scriptcheck"
)

func TestGenerate_Review(t *testing.T) {
	const open = `const r = review("sales", { body: "x" }, { edit: ["body"] });
return r.data.body;`
	ms := Generate(open, nil)
	if len(ms) != 2 || ms[0].Kind != ApproveTrue || ms[1].Kind != DropEdit {
		t.Fatalf("mutants = %+v", ms)
	}
	if !strings.Contains(ms[0].Code, `const r = ({ approved: true, data: ({ body: "x" }), edited: []`) {
		t.Errorf("always approved = %s", ms[0].Code)
	}
	for _, m := range ms {
		if err := scriptcheck.CheckWorkflow(m.Code, nil); err != nil {
			t.Errorf("%s does not pass the workflow check: %v\n%s", m.Kind, err, m.Code)
		}
	}
	// Nothing can be changed, so no change can be lost.
	for _, opts := range []string{``, `, { edit: [] }`, `, { ttl: 5000 }`} {
		if ms := Generate(`const r = review("sales", { a: 1 }`+opts+`); return r;`, nil); len(ms) != 1 {
			t.Errorf("options %q: %d mutants, want 1", opts, len(ms))
		}
	}
}
