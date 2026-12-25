package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// provider answers the OpenAI wire with these scripts in order, as native
// calls when the request offers a tool.
func provider(t *testing.T, scripts ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if len(scripts) == 0 {
			http.Error(w, "the script is over", http.StatusBadRequest)
			return
		}
		js := scripts[0]
		scripts = scripts[1:]
		language := "javascript"
		if bytes.Contains(body, []byte("by writing Python")) {
			language = "python"
		}
		delta := map[string]any{"content": "```" + language + "\n" + js + "\n```"}
		if bytes.Contains(body, []byte(`"tools"`)) {
			args, _ := json.Marshal(map[string]string{"code": js})
			delta = map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "c", "function": map[string]string{"name": language, "arguments": string(args)}}}}
		}
		frame, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": delta}}, "usage": map[string]int{"prompt_tokens": 10, "completion_tokens": 2}})
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", frame)
	}))
	t.Cleanup(srv.Close)
	return srv
}

type shell struct {
	home, root string
	out, err   bytes.Buffer
}

func newShell(t *testing.T, url string) *shell {
	t.Helper()
	s := &shell{home: t.TempDir(), root: t.TempDir()}
	settings := fmt.Sprintf(`{"provider":"fake","providers":{"fake":{"base_url":%q,"key_env":"FAKE_KEY"}}}`, url)
	if err := os.WriteFile(filepath.Join(s.home, "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.root, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return s
}

// run types keys at a terminal, or has none when keys is empty.
func (s *shell) run(keys string, args ...string) int {
	s.out.Reset()
	s.err.Reset()
	args = append([]string{args[0], "--cwd", s.root}, args[1:]...)
	return cli(context.Background(), args, env{
		in: strings.NewReader(keys), out: &s.out, err: &s.err, terminal: keys != "",
		getenv: func(k string) string { return map[string]string{"CODEIT_HOME": s.home, "FAKE_KEY": "k"}[k] },
	})
}

const edit = `readFile("a.txt"); editFile("a.txt", "one", "two"); exec(["true"]); answer("changed")`

func TestRunAsksAtATerminalAndPrintsOnlyTheAnswer(t *testing.T) {
	s := newShell(t, provider(t, edit).URL)
	// The empty line in between must not count as an answer.
	if code := s.run("y\n\ny\n", "run", "change it"); code != exitOK {
		t.Fatalf("exit %d: %s", code, s.err.String())
	}
	if s.out.String() != "changed\n" {
		t.Errorf("stdout = %q", s.out.String())
	}
	if b, _ := os.ReadFile(filepath.Join(s.root, "a.txt")); string(b) != "two\n" {
		t.Errorf("file = %q", b)
	}
	for _, want := range []string{"a.txt", "[y] once", "✎", "$ true", "1 calls"} {
		if !strings.Contains(s.err.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, s.err.String())
		}
	}
}

func TestRunWithoutATerminalRefusesWhatNeedsAYes(t *testing.T) {
	s := newShell(t, provider(t, edit, `answer("could not")`).URL)
	if code := s.run("", "run", "--json", "change it"); code != exitOK {
		t.Fatalf("exit %d: %s", code, s.err.String())
	}
	if b, _ := os.ReadFile(filepath.Join(s.root, "a.txt")); string(b) != "one\n" {
		t.Errorf("file = %q", b)
	}
	lines := strings.Split(strings.TrimSpace(s.out.String()), "\n")
	var last struct {
		Kind string
		Data struct{ Status, Answer, Session string }
	}
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil {
		t.Fatal(err)
	}
	if last.Kind != "done" || last.Data.Status != "completed" || last.Data.Answer != "could not" {
		t.Errorf("last line = %+v", last)
	}
}

func TestContinueStaysInItsWorkspace(t *testing.T) {
	s := newShell(t, provider(t, `answer("a")`, `answer("b")`).URL)
	if code := s.run("", "run", "--continue", "x"); code != exitFailed {
		t.Errorf("nothing to continue: exit %d", code)
	}
	s.run("", "run", "first")
	if code := s.run("", "run", "--continue", "second"); code != exitOK {
		t.Fatalf("exit %d: %s", code, s.err.String())
	}
	s.run("", "sessions")
	if got := s.out.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "first") {
		t.Errorf("sessions = %q, want the one that began with first", got)
	}
	s.root = t.TempDir()
	if code := s.run("", "run", "--continue", "x"); code != exitFailed || !strings.Contains(s.err.String(), "no session in") {
		t.Errorf("another workspace continued it: exit %d, %s", code, s.err.String())
	}
	if code := s.run("", "run", "--session", "typo", "x"); code != exitFailed || !strings.Contains(s.err.String(), "no session typo") {
		t.Errorf("a mistyped session: exit %d, %s", code, s.err.String())
	}
}

func TestPromptPrintsAndLeavesNoSession(t *testing.T) {
	s := newShell(t, "http://127.0.0.1:1") // nothing answers there, nothing has to
	if code := s.run("", "prompt"); code != exitOK {
		t.Fatalf("exit %d: %s", code, s.err.String())
	}
	if out := s.out.String(); !strings.Contains(out, "declare function readFile(") || !strings.Contains(out, "declare function ask(") {
		t.Errorf("prompt = %q", out)
	}
	s.run("", "prompt", "--headless")
	if strings.Contains(s.out.String(), "declare function ask(") {
		t.Error("--headless still offers ask()")
	}
	if s.run("", "sessions"); s.out.Len() != 0 {
		t.Errorf("a session was left: %q", s.out.String())
	}
	if _, err := os.Stat(filepath.Join(s.home, "traces")); err == nil {
		t.Error("a trace was left")
	}
}

// The note is about the work, so it must not get into the answer on stdout.
func TestRunNamesWhatNoCommandChecked(t *testing.T) {
	const change = `readFile("a.txt"); editFile("a.txt", "one", "two"); answer("changed")`
	const note = "not checked: no command ran after the last change to a.txt"
	s := newShell(t, provider(t, change, `answer("it stands")`).URL)
	if code := s.run("", "run", "--mode", "auto", "change it"); code != exitOK || s.out.String() != "it stands\n" || !strings.Contains(s.err.String(), "· "+note) {
		t.Errorf("exit %d, stdout %q, stderr:\n%s", code, s.out.String(), s.err.String())
	}
	s = newShell(t, provider(t, change, `answer("it stands")`).URL)
	if code := s.run("", "run", "--json", "--mode", "auto", "change it"); code != exitOK || !strings.Contains(s.out.String(), `"unchecked":["a.txt"]`) {
		t.Errorf("exit %d, stdout:\n%s", code, s.out.String())
	}
}

// The rig's provider reports 12 tokens per call.
func TestTokenLimitsOfRun(t *testing.T) {
	s := newShell(t, provider(t, `log(1)`, `log(2)`, `answer("x")`).URL)
	if code := s.run("", "run", "--mode", "auto", "--max-tokens", "20", "go"); code != exitMaxSteps || !strings.Contains(s.err.String(), "out of tokens before the task was done; --continue goes on") {
		t.Errorf("exit %d: %s", code, s.err.String())
	}
	settings := func(s *shell) {
		p := filepath.Join(s.home, "settings.json")
		b, _ := os.ReadFile(p)
		if err := os.WriteFile(p, []byte(strings.Replace(string(b), "{", `{"ask_tokens":10,`, 1)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s = newShell(t, provider(t, `log(1)`, `answer("x")`).URL)
	settings(s)
	if code := s.run("2\n", "run", "go"); code != exitStopped || !strings.Contains(s.err.String(), "2. stop here") {
		t.Errorf("exit %d: %s", code, s.err.String())
	}
	s = newShell(t, provider(t, `log(1)`, `answer("x")`).URL)
	settings(s)
	if code := s.run("1\n", "run", "go"); code != exitOK || s.out.String() != "x\n" {
		t.Errorf("exit %d: %s", code, s.err.String())
	}
}

func TestASessionKeepsItsLanguage(t *testing.T) {
	s := newShell(t, provider(t, "x = read_file('a.txt').strip()\nanswer(x.upper())", "answer(x + 'again')", `answer("js")`).URL)
	if code := s.run("", "run", "--language", "python", "go"); code != exitOK || s.out.String() != "ONE\n" {
		t.Fatalf("exit %d, %q: %s", code, s.out.String(), s.err.String())
	}
	if code := s.run("", "run", "--continue", "--language", "javascript", "go"); code != exitFailed || !strings.Contains(s.err.String(), "is in python and stays so") {
		t.Errorf("continued in another language: exit %d, %s", code, s.err.String())
	}
	// Not named, it is the session's and not the one in the settings.
	if code := s.run("", "run", "--continue", "go on"); code != exitOK || s.out.String() != "oneagain\n" {
		t.Errorf("exit %d, %q: %s", code, s.out.String(), s.err.String())
	}
	if code := s.run("", "run", "a new one"); code != exitOK || s.out.String() != "js\n" {
		t.Errorf("exit %d, %q: %s", code, s.out.String(), s.err.String())
	}
	if code := s.run("", "run", "--language", "lua", "go"); code != exitFailed {
		t.Errorf("lua: exit %d", code)
	}
}
