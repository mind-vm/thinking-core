package ext_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/ext"
)

// JavaScript makes text of anything, so a slip in a script used to overwrite
// a file with "NaN" and report success. The file has to stay as it was, and
// the error has to name what arrived.
func TestOnlyTextIsWritten(t *testing.T) {
	const before = "package x\n"
	for _, tc := range []struct{ script, says string }{
		// From a recorded run: Go's raw string inside a template literal.
		{"writeFile(\"a.go\", `package y\nvar re = regexp.MustCompile(`-+`)\n`)", "it is NaN. The file was not changed. A backtick inside a template literal"},
		{`writeFile("a.go", undefined)`, "undefined"},
		{`writeFile("a.go")`, "undefined"},
		{`writeFile("a.go", null)`, "null"},
		{`writeFile("a.go", 42)`, "the number 42"},
		{`writeFile("a.go", 1.5)`, "the number 1.5"},
		{`writeFile("a.go", true)`, "the boolean true"},
		{`writeFile("a.go", ["a", 1])`, "lines[1] is not a string"},
		{`writeFile("a.go", ["a", , "b"])`, "lines[1] is not a string"},
		{`writeFile("a.go", ['fmt.Print("x\n")'])`, "lines[0] holds a line break"},
		{`writeFile("a.go", ["a\r\n"])`, "lines[0] holds a line break"},
		{`writeFile("a.go", ["a\rb"])`, "lines[0] holds a line break"},
		{`editFile("a.go", ["package x"], "y")`, "the text to find must be a string, but it is an array"},
		{`editFile("a.go", "package x", ["a", "b"])`, "the replacement must be a string, but it is an array"},
		{`writeFile("a.go", {a: 1})`, "an object"},
		{`writeFile("a.go", () => "x")`, "a function"},
		{`editFile("a.go", "package x", 0 / 0)`, "the replacement must be a string, but it is NaN"},
		{`editFile("a.go", "package x")`, "the replacement must be a string, but it is undefined"},
		{`editFile("a.go", "package x", (m) => m)`, "a function"},
		{`editFile("a.go", /package/, "x")`, "the text to find must be a string, but it is a regular expression"},
	} {
		t.Run(tc.script, func(t *testing.T) {
			sb, dir := workspaceAt(t, map[string]string{"a.go": before}, ext.WorkspaceOptions{}, nil)
			_, _, err := sb.ExecuteTurn(tc.script, nil)
			if err == nil || !strings.Contains(err.Error(), tc.says) || !strings.Contains(strings.ToLower(err.Error()), "the file was not changed") {
				t.Errorf("error = %v, want it to say %q and that nothing changed", err, tc.says)
			}
			got, readErr := os.ReadFile(filepath.Join(dir, "a.go"))
			if readErr != nil || string(got) != before {
				t.Errorf("the file is now %q (%v)", got, readErr)
			}

			sim, _ := simSandbox(t, map[string]string{"a.go": before}, ext.WorkspaceOptions{})
			if _, _, err := sim.ExecuteTurn(tc.script, nil); err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("simulated: error = %v, want %q", err, tc.says)
			}
		})
	}
}

// Empty text is text: it empties a file, and deletes what an edit found.
func TestEmptyTextIsWritten(t *testing.T) {
	sb, dir := workspaceAt(t, map[string]string{"a.go": "package x\n", "b.go": "one two"}, ext.WorkspaceOptions{}, nil)
	if _, _, err := sb.ExecuteTurn(`writeFile("a.go", ""); editFile("b.go", " two", ""); writeFile("c.go", String(42));`, nil); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"a.go": "", "b.go": "one", "c.go": "42"} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			t.Errorf("%s = %q (%v), want %q", name, got, err, want)
		}
	}
}

// The lines are what the pack declares. The backtick and the \n are the two
// things that broke files when code was written as one template literal.
func TestLinesAreWritten(t *testing.T) {
	for _, tc := range []struct{ name, script, want string }{
		{"code", "writeFile('f', ['var re = MustCompile(`-+`)', '', 'print(\"a\\\\n\")'])", "var re = MustCompile(`-+`)\n\nprint(\"a\\n\")\n"},
		{"a last empty entry adds no second break", `writeFile("f", ["a", ""])`, "a\n"},
		{"nothing", `writeFile("f", [])`, ""},
		{"one empty line is an empty file", `writeFile("f", [""])`, ""},
		{"a string stays as it is", `writeFile("f", "a\nb")`, "a\nb"},
		{"Windows line ends survive a split", `writeFile("f", readFile("crlf").split("\n"))`, "a\r\nb\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"crlf": "a\r\nb\r\n"}
			sb, dir := workspaceAt(t, files, ext.WorkspaceOptions{}, nil)
			if _, _, err := sb.ExecuteTurn(tc.script, nil); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(filepath.Join(dir, "f")); err != nil || string(got) != tc.want {
				t.Errorf("the file is %q (%v), want %q", got, err, tc.want)
			}
			sim, _ := simSandbox(t, files, ext.WorkspaceOptions{})
			var got string
			if err := json.Unmarshal([]byte(run(t, sim, tc.script+`; return readFile("f")`)), &got); err != nil || got != tc.want {
				t.Errorf("simulated: %q (%v), want %q", got, err, tc.want)
			}
		})
	}
}
