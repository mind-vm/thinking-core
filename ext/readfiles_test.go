package ext_test

import (
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/ext"
	"github.com/mind-vm/thinking-core/sandbox"
)

func TestReadFiles(t *testing.T) {
	sb, _ := workspaceAt(t, map[string]string{"a.go": "1\n2\n3\n4\n", "b.go": "b", "odd:7": "really"}, ext.WorkspaceOptions{}, nil)
	for script, want := range map[string]string{
		`return readFiles(["a.go", "b.go"])`:            `{"a.go":"1\n2\n3\n4\n","b.go":"b"}`,
		`return readFiles(["a.go:2-3", "a.go:4"])`:      `{"a.go:2-3":"2\n3","a.go:4":"4\n"}`,
		`return readFiles(["odd:7"])`:                   `{"odd:7":"really"}`,
		`return readFiles("b.go")`:                      `{"b.go":"b"}`,
		`return Object.keys(readFiles(["b.go","no"]))`:  `["b.go","no"]`,
		`return readFiles(["b.go","no"]).no`:            `"(not read: statat no: no such file or directory)"`,
		`return readFiles(["b.go","a.go:3-1"])["b.go"]`: `"b"`,
	} {
		if got := run(t, sb, script); got != want {
			t.Errorf("%s\n got %s\nwant %s", script, got, want)
		}
	}
	for script, want := range map[string]string{
		`readFiles(["no", "../x"])`: "no: statat no",
		`readFiles([])`:             "pass an array of paths",
		`readFiles(["b.go", 3])`:    "pass an array of paths",
	} {
		if msg := runErr(t, sb, script); !strings.Contains(msg, want) {
			t.Errorf("%s: %q, want %q", script, msg, want)
		}
	}
}

// What was read in a group may be changed, and nothing else.
func TestReadFilesCountsAsReading(t *testing.T) {
	sb, _ := workspaceAt(t, map[string]string{"a.go": "a", "b.go": "b", "c.go": "c"},
		ext.WorkspaceOptions{RequireReadBeforeWrite: true}, sandbox.AllowAll)
	run(t, sb, `readFiles(["a.go", "b.go:1-1"]); editFile("a.go", "a", "A"); editFile("b.go", "b", "B"); return 1`)
	if msg := runErr(t, sb, `editFile("c.go", "c", "C")`); !strings.Contains(msg, "has not been read") {
		t.Errorf("a file that was not read: %q", msg)
	}
}

// The logged form is what the model reads; it has to show text as text.
func TestReadFilesLogsReadably(t *testing.T) {
	sb, _ := workspaceAt(t, map[string]string{"a.go": "x := \"1\"\ny\n", "b.go": "one"}, ext.WorkspaceOptions{}, nil)
	logs, _, err := sb.ExecuteTurn(`log(readFiles(["b.go", "a.go"]))`, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"a.go\": |\n    x := \"1\"\n    y\n  \"b.go\": \"one\"\n}"
	if strings.TrimSpace(logs) != want {
		t.Errorf("logged\n%s\nwant\n%s", logs, want)
	}
}
