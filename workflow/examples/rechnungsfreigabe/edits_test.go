package rechnungsfreigabe_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/workflow/cmd/workflow/cli"
	"github.com/mind-vm/thinking-core/workflow/examples/rechnungsfreigabe/host"
)

func diagramEdit(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	caps, effects := host.New(host.Backend{})
	var stdout, stderr bytes.Buffer
	full := append([]string{"diagram", "edit", "--file", "rechnungsfreigabe.json", "--definitions", "."}, args...)
	code := cli.Run(context.Background(), full, &stdout, &stderr, cli.Options{Capabilities: caps, Effects: effects})
	return code, stdout.String(), stderr.String()
}

// The goldens are the diffs a person reviews; a change to them is a change to
// what the command tells the author, so it is made by hand, not regenerated.
func TestDiagramEditGoldens(t *testing.T) {
	for _, name := range []string{"schwelle_15000", "mahnfrist_45d", "controlling"} {
		t.Run(name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "new.json")
			code, stdout, stderr := diagramEdit(t, "--edits", "edits/"+name+".json", "--roles", "controlling", "--out", out)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			want, err := os.ReadFile("edits/" + name + ".diff")
			if err != nil {
				t.Fatal(err)
			}
			if stdout != string(want) {
				t.Errorf("diff differs from edits/%s.diff:\n%s", name, stdout)
			}
			if b, err := os.ReadFile(out); err != nil || !strings.Contains(string(b), `"code":`) || strings.Contains(string(b), "code_file") {
				t.Errorf("--out must hold the code inline: %v\n%s", err, b)
			}
		})
	}
}

func TestDiagramEditRefusal(t *testing.T) {
	code, stdout, stderr := diagramEdit(t, "--edits", "edits/controlling.json")
	if code != 1 || stdout != "" || !strings.Contains(stderr, "unknown_role") {
		t.Fatalf("exit %d, stdout %q, stderr %q: want 1, empty, unknown_role", code, stdout, stderr)
	}
}

func TestDiagramEditUsage(t *testing.T) {
	if code, _, _ := diagramEdit(t); code != 2 {
		t.Fatalf("no --edits: exit %d, want 2", code)
	}
}
