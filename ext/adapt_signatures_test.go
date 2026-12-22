package ext_test

import (
	"context"
	"os"
	"reflect"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/ext"
	"github.com/mind-vm/thinking-core/sandbox"
)

// agentloop.ReplyAdapter places a native tool call's named arguments by the
// signatures it reads from the sandbox prompt. These are the declarations a
// coding agent's calls land on, so a reworded pack prompt that the reader
// can no longer parse would silently turn editFile(path, find, replace)
// into a call with its arguments in the wrong places.
func TestWorkspaceAndExecSignaturesAreReadable(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	sb := sandbox.New(
		ext.WorkspacePack(context.Background(), root, ext.WorkspaceOptions{}),
		ext.ExecPack(context.Background(), root, ext.ExecOptions{}),
	)
	fns := agentloop.FunctionsFromPrompt(sb.SystemPrompt())
	for name, want := range map[string][]string{
		"readFile":  {"path", "opts"},
		"readFiles": {"paths"},
		"writeFile": {"path", "content"},
		"editFile":  {"path", "find", "replace", "opts"},
		"listDir":   {"path"},
		"glob":      {"pattern"},
		"grep":      {"pattern", "opts"},
		"exec":      {"argv", "opts"},
	} {
		if got := fns[name]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: params %q, want %q", name, got, want)
		}
	}
}
