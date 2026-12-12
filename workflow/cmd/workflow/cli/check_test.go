package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// `workflow check` is the offline half of publishing: it must say yes to what
// PutDefinition would accept and no, with the rule and its line, to what it
// would refuse, and read the code from code_file as publishing does.
func TestCheckCommand(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := write("good.json", `{"id":"wf","kind":"workflow","code_file":"good.js"}`)
	write("good.js", "stage(\"a\");\nreturn input;\n")
	bad := write("bad.json", `{"id":"wf","kind":"workflow","code_file":"bad.js"}`)
	write("bad.js", "const x = 1;\nif (input.ok) { return x; }\n")
	both := write("both.json", `{"id":"wf","kind":"workflow","code":"return 1;","code_file":"good.js"}`)
	agent := write("agent.json", `{"id":"a","model":"m"}`)

	run := func(file string) (int, string) {
		var out, errb bytes.Buffer
		code := Run(context.Background(), []string{"check", "--file", file}, &out, &errb, Options{})
		return code, out.String() + errb.String()
	}
	if code, out := run(good); code != 0 || !strings.Contains(out, "ok") {
		t.Errorf("good: %d %q", code, out)
	}
	if code, out := run(bad); code != 1 || !strings.Contains(out, "line 2") || !strings.Contains(out, "when(") {
		t.Errorf("bad: %d %q, want exit 1 naming line 2 and when()", code, out)
	}
	if code, out := run(both); code != 1 || !strings.Contains(out, "not both") {
		t.Errorf("both: %d %q", code, out)
	}
	if code, out := run(agent); code != 1 || !strings.Contains(out, "agent definition") {
		t.Errorf("agent: %d %q", code, out)
	}
}
