package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/codeit/diff"
)

func body(p Preview) string {
	var b strings.Builder
	for _, h := range p.Hunks {
		for _, l := range h.Lines {
			if l.Op != diff.Same {
				b.WriteString(string(l.Op) + l.Text + "\n")
			}
		}
	}
	return b.String()
}

func TestPreviewOfAFileChange(t *testing.T) {
	dir := t.TempDir()
	for name, s := range map[string]string{"a.txt": "one\ntwo\none\n", "bin": "\x00\x01"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	all := map[string]any{"all": true}
	for _, tc := range []struct {
		name string
		fn   string
		path string
		args []any
		want string
		new  bool
		note string
	}{
		{"an edit", "editFile", "a.txt", []any{"a.txt", "two", "2"}, "-two\n+2\n", false, ""},
		{"every match", "editFile", "a.txt", []any{"a.txt", "one", "1", all}, "-one\n+1\n-one\n+1\n", false, ""},
		{"overwriting", "writeFile", "a.txt", []any{"a.txt", "one\n"}, "-two\n-one\n", false, ""},
		{"overwriting with lines", "writeFile", "a.txt", []any{"a.txt", []any{"one", "2", "one"}}, "-two\n+2\n", false, ""},
		{"not writable", "writeFile", "a.txt", []any{"a.txt", 1}, "", false, "cannot be shown"},
		{"a new file", "writeFile", "sub/n.txt", []any{"sub/n.txt", "x\n"}, "+x\n", true, ""},
		{"no change", "writeFile", "a.txt", []any{"a.txt", "one\ntwo\none\n"}, "", false, "stays as it is"},
		{"binary", "writeFile", "bin", []any{"bin", "x"}, "", false, "not a text file"},
		{"huge", "writeFile", "a.txt", []any{"a.txt", strings.Repeat("x", maxPreviewBytes+1)}, "", false, "too large"},
		{"a directory", "writeFile", ".", []any{".", "x"}, "", false, "cannot be read"},
	} {
		p := preview(root, tc.fn, []string{tc.path}, tc.args)
		if p.Path != tc.path || p.New != tc.new || body(p) != tc.want || !strings.Contains(p.Note, tc.note) || (tc.note == "") != (p.Note == "") {
			t.Errorf("%s: %+v\n%s", tc.name, p, body(p))
		}
	}
}

func TestPreviewOfTheRest(t *testing.T) {
	p := preview(nil, "exec", nil, []any{[]any{"go", "test"}, map[string]any{"cwd": "sub", "env": map[string]any{"B": "2", "A": "1"}, "input": "in"}})
	if strings.Join(p.Argv, "|") != "go|test" || p.Cwd != "sub" || strings.Join(p.Env, "|") != "A=1|B=2" || p.Input != "in" {
		t.Errorf("exec: %+v", p)
	}
	p = preview(nil, "http", nil, []any{"https://x.example/", map[string]any{"method": "post", "body": "b"}})
	if p.Method != "POST" || p.URL != "https://x.example/" || p.Body != "b" {
		t.Errorf("http: %+v", p)
	}
	if p = preview(nil, "mcp.x.y", nil, []any{map[string]any{"k": "v"}}); !strings.Contains(p.Args, `"k": "v"`) {
		t.Errorf("an unknown function: %+v", p)
	}
}

// What was shown is what the file becomes, through the real gate.
func TestTheApprovedPreviewIsWhatHappens(t *testing.T) {
	r := newRig(t, ModeAsk, true, `readFile("a.txt"); editFile("a.txt", "one", "$& two\nthree")`, `exec(["true"]); answer("x")`)
	before := r.file(t)
	_, asked := r.say(t, "go", Answer{Allow: true}, Answer{Allow: true})
	p := asked[0].Preview
	var next strings.Builder
	for _, h := range p.Hunks {
		for _, l := range h.Lines {
			if l.Op != diff.Delete {
				next.WriteString(l.Text + "\n")
			}
		}
	}
	if before == r.file(t) || next.String() != r.file(t) || p.Added != 2 || p.Removed != 1 {
		t.Errorf("shown %q (+%d −%d), the file is %q", next.String(), p.Added, p.Removed, r.file(t))
	}
	if c := asked[1].Preview; strings.Join(c.Argv, " ") != "true" {
		t.Errorf("the command's preview: %+v", c)
	}
}
