package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/codeit/config"
	"github.com/mind-vm/thinking-core/skills"
)

// result is what the model was told after its nth script.
func (r *rig) result(n int) string {
	ms := r.model.reqs[n].Messages
	for i := len(ms) - 1; i >= 0; i-- {
		if ms[i].Role == "user" && !strings.HasPrefix(ms[i].Content, "variables") {
			return ms[i].Content
		}
	}
	return ""
}

func TestASessionInPython(t *testing.T) {
	r := newRigIn(t, Python, ModeAsk, true,
		"found = grep('one', files='*.txt', context=1)\ntext = read_file('a.txt', offset=1, limit=1)\nprint(found[0]['path'], text, [f['name'] for f in list_dir()])",
		"print(edit_file('a.txt', text.strip(), 'two'))\nwrite_file('src/new.py', r\"\"\"print('`a`\\n')\n\"\"\")\nfor path, body in read_files(['a.txt', 'src/new.py']).items(): print(path, body)",
		"r = run(['sh_is_not_needed'], timeout_ms=5000)",
		"r = run(['echo', 'a b'], cwd='src', env={'X': '1'})\nprint(r['code'], r['stdout'])",
		"edit_file('a.txt', 'gone', 'x')",
		"answer({'done': text.strip()})")
	yes := Answer{Allow: true}
	done, asked := r.say(t, "go", yes, yes, Answer{Reason: "not that"}, yes)
	if done.Err != nil || !strings.Contains(done.Result.FinalText, `"done":"one"`) {
		t.Fatalf("done = %+v\nlast result: %s", done, r.result(len(r.model.reqs)-1))
	}
	if r.file(t) != "two\n" {
		t.Errorf("a.txt = %q", r.file(t))
	}
	if b, _ := os.ReadFile(filepath.Join(r.root, "src/new.py")); string(b) != "print('`a`\\n')\n" {
		t.Errorf("new.py = %q", b)
	}
	for i, want := range []string{"a.txt one", "1\na.txt two", "not that", "0 a b", "edit_file: "} {
		if got := r.result(i + 1); !strings.Contains(got, want) {
			t.Errorf("after script %d the model reads %q, want %q in it", i+1, got, want)
		}
	}
	// A person decides about the same calls, whatever language they come from.
	if len(asked) != 4 {
		t.Fatalf("asked %d times", len(asked))
	}
	if p := asked[0].Preview; p.Path != "a.txt" || p.Added != 1 || p.Removed != 1 {
		t.Errorf("preview of the edit = %+v", p)
	}
	if p := asked[1].Preview; !p.New || p.Added != 1 {
		t.Errorf("preview of the new file = %+v", p)
	}
	if p := asked[3].Preview; p.Command() != `echo "a b"` || p.Cwd != "src" || len(p.Env) != 1 {
		t.Errorf("preview of the command = %+v", p)
	}
	if u := done.Unchecked; len(u) != 0 {
		t.Errorf("unchecked = %q, but a command ran after the changes", u)
	}

	// The next message finds the variables of the last one.
	r.model.js = []string{"answer(found[0]['path'])"}
	if done, _ := r.say(t, "again"); done.Err != nil || done.Result.FinalText != "a.txt" {
		t.Errorf("the next message: %+v", done)
	}
}

func TestPythonStopsWhatNeedsAYesWithoutAPerson(t *testing.T) {
	r := newRigIn(t, Python, ModeAsk, false,
		"try:\n    read_file('a.txt')\n    edit_file('a.txt', 'one', 'two')\nexcept Exception as e:\n    print('refused', e)", "answer('x')")
	if done, _ := r.say(t, "go"); done.Err != nil || r.file(t) != "one\n" || !strings.Contains(r.result(1), "refused") {
		t.Errorf("done %+v, file %q, result %q", done, r.file(t), r.result(1))
	}
}

func TestCancelStopsAPythonScript(t *testing.T) {
	r := newRigIn(t, Python, ModeAuto, true, "while True:\n    pass")
	ctx, cancel := context.WithCancel(context.Background())
	ch, err := r.Run(ctx, "go")
	if err != nil {
		t.Fatal(err)
	}
	for m := range ch {
		if _, ok := m.(Usage); ok {
			cancel()
		}
	}
	cancel()
	r.model.js = []string{"answer('on')"}
	if done, _ := r.say(t, "next"); done.Result.FinalText != "on" {
		t.Errorf("after a stop: %+v", done)
	}
}

func TestThePromptSpeaksOneLanguage(t *testing.T) {
	for _, channel := range []string{"text", "tool"} {
		r := newRigIn(t, Python, ModeAsk, true)
		r.model.lang = Python
		m := r.Agent.Model()
		m.Channel = channel
		r.SetModel(m)
		p, err := r.Prompt(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"note(", "JavaScript", "javascript", "readFile", "log(", "declare function", "exec("} {
			if strings.Contains(p, bad) {
				t.Errorf("%s: the prompt for Python says %q", channel, bad)
			}
		}
		for _, want := range []string{"def read_files(", "def run(", "You solve tasks by writing Python", `print(path, text, sep="\n")`} {
			if !strings.Contains(p, want) {
				t.Errorf("%s: the prompt lacks %q", channel, want)
			}
		}
	}
}

// A function a pack gains is invisible in Python until somebody writes its
// signature, and nothing else would tell.
func TestPythonHasEveryFunction(t *testing.T) {
	r := newRigIn(t, Python, ModeAsk, true)
	r.skills = []skills.Skill{{Name: "s", Description: "d"}}
	model := config.Resolved{Model: config.Model{Channel: "tool"}}
	known := map[string]bool{}
	for _, f := range pythonFuncs {
		known[f.Name] = true
	}
	there := map[string]bool{}
	for _, c := range r.capabilities(&meter{}, model, &person{root: r.Agent.root}) {
		packs, err := c.Build(agentloop.BuildContext{Ctx: context.Background()})
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range packs {
			for _, f := range p.Funcs {
				there[f.Name] = true
				if !known[f.Name] && notInPython[f.Name] == "" {
					t.Errorf("%s of the pack %s has no signature in pythonFuncs", f.Name, p.Name)
				}
			}
		}
	}
	for name := range known {
		if !there[name] && !strings.HasPrefix(name, "skill") {
			t.Errorf("pythonFuncs has %s, which no pack offers", name)
		}
	}
}

func TestUnknownLanguage(t *testing.T) {
	_, _, err := New(Config{Root: t.TempDir(), SessionID: "s", Store: newRig(t, ModeAsk, false).cfg.Store, Language: "lua",
		Model: config.Resolved{Client: &script{}}})
	if err == nil || !strings.Contains(err.Error(), "lua") {
		t.Errorf("err = %v", err)
	}
}
