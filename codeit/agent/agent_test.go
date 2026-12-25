package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mind-vm/thinking-core/agentloopsql"
	"github.com/mind-vm/thinking-core/codeit/config"
	"github.com/mind-vm/thinking-core/codeit/trace"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/llm/tape"
	"github.com/mind-vm/thinking-core/sandbox"
)

// script is a model that answers with these scripts in order.
type script struct {
	mu   sync.Mutex
	js   []string
	lang string // of the fence
	reqs []llm.CompletionRequest
}

func (s *script) Name() string { return "script" }
func (s *script) Complete(ctx context.Context, req llm.CompletionRequest) (llm.CompletionResponse, error) {
	return s.Stream(ctx, req, nil)
}
func (s *script) Stream(ctx context.Context, req llm.CompletionRequest, _ func(string)) (llm.CompletionResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return llm.CompletionResponse{}, err
	}
	s.reqs = append(s.reqs, req)
	if len(s.js) == 0 {
		return llm.CompletionResponse{}, errors.New("the script is over")
	}
	js := s.js[0]
	s.js = s.js[1:]
	if text, ok := strings.CutPrefix(js, "TEXT "); ok {
		return llm.CompletionResponse{Content: text, InputTokens: 100, OutputTokens: 10}, nil
	}
	return llm.CompletionResponse{Content: "```" + s.lang + "\n" + js + "\n```", InputTokens: 100, CachedTokens: 60, OutputTokens: 10}, nil
}

type rig struct {
	*Agent
	model *script
	root  string
	trace *trace.Log
}

func newRig(t *testing.T, mode Mode, attended bool, js ...string) *rig {
	t.Helper()
	return newRigIn(t, JavaScript, mode, attended, js...)
}

func newRigIn(t *testing.T, language string, mode Mode, attended bool, js ...string) *rig {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := agentloopsql.Open(":memory:", nil)
	if err != nil {
		t.Fatal(err)
	}
	log, err := trace.Open(t.TempDir(), "s1", nil)
	if err != nil {
		t.Fatal(err)
	}
	m := &script{js: js, lang: language}
	a, warn, err := New(Config{
		Root: root, Home: t.TempDir(), SessionID: "s1", Store: store, Mode: mode, Language: language, Attended: attended, Trace: log,
		Model: config.Resolved{ID: "m", Provider: "p", Client: m, Secret: "sk-very-secret"},
	})
	if err != nil || len(warn) != 0 {
		t.Fatal(err, warn)
	}
	t.Cleanup(func() { a.Close(); log.Close(); store.Close() })
	return &rig{Agent: a, model: m, root: root, trace: log}
}

// say runs one message, answering approvals from answers in order.
func (r *rig) say(t *testing.T, msg string, answers ...Answer) (Done, []Approval) {
	t.Helper()
	ch, err := r.Run(context.Background(), msg)
	if err != nil {
		t.Fatal(err)
	}
	var asked []Approval
	var done Done
	for m := range ch {
		switch m := m.(type) {
		case Approval:
			if len(asked) >= len(answers) {
				t.Errorf("unexpected question: %s", m.Question)
				m.Reply(Answer{})
			} else {
				m.Reply(answers[len(asked)])
			}
			asked = append(asked, m)
		case Done:
			done = m
		}
	}
	return done, asked
}

func (r *rig) file(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.root, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const edit = `readFile("a.txt"); editFile("a.txt", "one", "two"); `

func TestAnApprovalCarriesTheCallAndOnceMeansOnce(t *testing.T) {
	r := newRig(t, ModeAsk, true,
		edit+`editFile("a.txt", "two", "three"); log(readFile("a.txt"))`,
		`exec(["true"]); answer("done")`)
	done, asked := r.say(t, "go", Answer{Allow: true}, Answer{Allow: true}, Answer{Allow: true})
	if done.Err != nil || done.Result.FinalText != "done" || r.file(t) != "three\n" {
		t.Fatalf("done = %+v, file %q", done, r.file(t))
	}
	if len(asked) != 3 {
		t.Fatalf("asked %d times, want each edit and the command", len(asked))
	}
	if a := asked[0]; a.Func != "editFile" || len(a.Args) < 3 || a.Args[0] != "a.txt" || a.Args[1] != "one" || a.Args[2] != "two" {
		t.Errorf("approval = %+v; a preview needs the call's arguments", a)
	}
}

func TestAlwaysCoversTheFileAndTheNextMessage(t *testing.T) {
	r := newRig(t, ModeAsk, true,
		edit+`editFile("a.txt", "two", "three"); exec(["true"]); answer("a")`,
		`readFile("a.txt"); editFile("a.txt", "three", "four"); exec(["true"]); answer("b")`)
	always := Answer{Allow: true, Always: true}
	if _, asked := r.say(t, "one", always, always); len(asked) != 2 {
		t.Errorf("first message asked %d times, want the file and the command once each", len(asked))
	}
	if _, asked := r.say(t, "two"); len(asked) != 0 || r.file(t) != "four\n" {
		t.Errorf("second message asked %d times, file %q", len(asked), r.file(t))
	}
}

func TestANoWithAReasonReachesTheModel(t *testing.T) {
	r := newRig(t, ModeAsk, true, edit, `answer("ok")`)
	r.say(t, "go", Answer{Reason: "use b.txt"})
	last := r.model.reqs[1].Messages
	if got := last[len(last)-1].Content; !strings.Contains(got, "the user declined this") || !strings.Contains(got, "use b.txt") {
		t.Errorf("the model read %q", got)
	}
	if r.file(t) != "one\n" {
		t.Error("a declined edit was made")
	}
}

func TestModes(t *testing.T) {
	for _, tc := range []struct {
		mode Mode
		js   string
		want string // the log
	}{
		{ModePlan, edit, "plans"},
		{ModePlan, `exec(["true"])`, "plans"},
		{ModeAsk, edit, "not permitted"},
		{ModeAutoEdit, edit + `log("edited")`, "edited"},
		{ModeAutoEdit, `exec(["true"])`, "not permitted"},
		{ModeAuto, edit + `log(exec(["true"]).code)`, "0"},
		{ModeAuto, `exec(["git", "-C", ".", "push"])`, "needs a yes"},
	} {
		// Nobody is there, so what a mode does not allow is refused.
		r := newRig(t, tc.mode, false, tc.js, `answer("x")`)
		r.say(t, "go")
		msgs := r.model.reqs[1].Messages
		if got := msgs[len(msgs)-1].Content; !strings.Contains(got, tc.want) {
			t.Errorf("%s: %s\n got %q, want it to contain %q", tc.mode, tc.js, got, tc.want)
		}
		if strings.Contains(r.model.reqs[0].Messages[0].Content, "declare function ask(") {
			t.Errorf("%s: ask() is offered with nobody to answer", tc.mode)
		}
	}
}

func TestGuarded(t *testing.T) {
	for cmd, want := range map[string]bool{
		"go test ./...": false, "rm a.txt": false, "rm -f a.txt": false, "git status": false, "git commit -m x": false,
		"git reset HEAD a": false, "git checkout -b x": false,
		"rm -rf .": true, "rm -fR x": true, "rm --recursive x": true, "/bin/rm -r x": true, "sudo ls": true, "bash -c ls": true,
		"git push": true, "git -C x push": true, "git -c a=b --no-pager push": true, "git reset --hard": true, "git clean -fd": true, "git checkout -- .": true,
	} {
		var argv []any
		for _, w := range strings.Fields(cmd) {
			argv = append(argv, w)
		}
		if got := guarded(sandbox.Call{Name: "exec", Args: []any{argv}}) != ""; got != want {
			t.Errorf("%s: guarded = %v, want %v", cmd, got, want)
		}
	}
	if guarded(sandbox.Call{Name: "exec", Args: []any{"rm -rf ."}}) == "" {
		t.Error("a shell string was let through")
	}
}

func TestCancelEndsARunThatWaitsForAPerson(t *testing.T) {
	r := newRig(t, ModeAsk, true, edit)
	ctx, cancel := context.WithCancel(context.Background())
	ch, err := r.Run(ctx, "go")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(ctx, "again"); !errors.Is(err, ErrBusy) {
		t.Errorf("a second run: %v, want ErrBusy", err)
	}
	var done *Done
	for m := range ch {
		switch m := m.(type) {
		case Approval:
			cancel() // and never reply
		case Done:
			done = &m
		}
	}
	if done == nil || done.Err == nil {
		t.Fatalf("done = %+v, want an error", done)
	}
	if r.file(t) != "one\n" {
		t.Error("the edit was made")
	}
	cancel()
	r.model.js = []string{`answer("back")`}
	if d, _ := r.say(t, "next"); d.Result.FinalText != "back" {
		t.Errorf("after a cancelled run: %+v", d)
	}
}

func TestTheModelCanChangeBetweenMessages(t *testing.T) {
	r := newRig(t, ModeAsk, false, `answer("a")`)
	r.say(t, "first")
	next := &script{lang: JavaScript, js: []string{`answer("b")`}}
	r.SetModel(config.Resolved{ID: "m2", Client: next, Model: config.Model{Channel: "tool"}})
	d, _ := r.say(t, "second")
	if d.Result.FinalText != "b" {
		t.Fatalf("done = %+v", d)
	}
	req := next.reqs[0]
	if req.Model != "m2" || len(req.Tools) != 1 {
		t.Errorf("model %q with %d tools", req.Model, len(req.Tools))
	}
	var all string
	for _, m := range req.Messages {
		all += m.Content + "\n"
	}
	if !strings.Contains(all, "first") {
		t.Error("the new model does not see the conversation")
	}
}

func TestTheTraceHoldsTheRunWithoutTheKey(t *testing.T) {
	r := newRig(t, ModeAuto, false, `log("key sk-very-secret")`, `answer("done")`)
	d, _ := r.say(t, "go")
	if want := (Tokens{Calls: 2, In: 200, Cached: 120, Out: 20}); d.Tokens != want {
		t.Errorf("tokens = %+v, want %+v", d.Tokens, want)
	}
	if err := r.trace.Close(); err != nil {
		t.Fatal(err)
	}
	p, err := tape.Open(r.trace.Calls)
	if err != nil || p.Remaining() != 2 {
		t.Fatalf("the calls are no tape of two: %v", err)
	}
	events, err := os.ReadFile(r.trace.Events)
	if err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(r.trace.Calls)
	if strings.Contains(string(events)+string(calls), "sk-very-secret") {
		t.Error("the key is in the trace")
	}
	for _, want := range []string{`"kind":"run"`, `"message":"go"`, `"type":"execute_js"`, `"kind":"usage"`, `"kind":"done"`} {
		if !strings.Contains(string(events), want) {
			t.Errorf("the events lack %s", want)
		}
	}
}

func TestInstructionsFallBackToClaude(t *testing.T) {
	write := func(dir, name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	text := func(root, home string) (s string) {
		docs, err := instructions(root, home)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range docs {
			s += d.Content + ";"
		}
		return s
	}
	root, home := t.TempDir(), t.TempDir()
	write(home, "AGENTS.md", "global")
	write(root, "CLAUDE.md", "claude")
	if got := text(root, home); got != "global;claude;" {
		t.Errorf("only CLAUDE.md: %q", got)
	}
	write(root, "AGENTS.md", "agents")
	if got := text(root, home); got != "global;agents;" {
		t.Errorf("both: %q", got)
	}
}

// A run that ends in text is checked like one that calls answer(): a plan is
// no result, and neither is a change nothing ran on.
func TestATextEndingIsHeldWhenWorkIsLeft(t *testing.T) {
	r := newRig(t, ModeAuto, false,
		edit+`exec(["true"]); log("ok")`, "TEXT The cause is clear. Now I'll add the test.", `answer("done")`,
		`readFile("a.txt"); editFile("a.txt", "two", "three")`, "TEXT Changed it.", "TEXT Changed it, and that is all.")
	r.SetModel(config.Resolved{ID: "m", Client: r.model, Model: config.Model{Channel: "tool"}})
	if d, _ := r.say(t, "one"); d.Result.FinalText != "done" {
		t.Errorf("a plan ended the run: %q", d.Result.FinalText)
	}
	d, _ := r.say(t, "two")
	last := r.model.reqs[len(r.model.reqs)-1].Messages
	if got := last[len(last)-1].Content; !strings.Contains(got, "a.txt changed after the last command") {
		t.Errorf("the model read %q", got)
	}
	if d.Result.FinalText != "Changed it, and that is all." {
		t.Errorf("answer = %q", d.Result.FinalText)
	}
}
