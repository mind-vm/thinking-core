package cli

import (
	"context"
	"github.com/mind-vm/thinking-core/ext"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/agentloopmem"
	"github.com/mind-vm/thinking-core/llm"
)

// codingRun drives the CLI's own capabilities and answer check over a
// workspace holding old.txt.
func codingRun(t *testing.T, replies ...llm.CompletionResponse) (*fakeLLM, string, agentloop.RunResult) {
	t.Helper()
	if _, err := exec.LookPath("true"); err != nil {
		t.Skip("this runs `true`")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "old.txt"), []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	o, unchecked := &options{approval: approvalAuto}, &ext.ChangeWatch{}
	p, _ := prompterFor(t, o.approval, "")
	fake := &fakeLLM{resp: replies}
	cfg := o.loopConfig(fake, buildCapabilities(o, nil, p.questions(), root, unchecked, nil), agentloopmem.NewSessionStore(nil), agentloopmem.NewStepStore(), o.gateFor(p, nil))
	cfg.Resolver = cliResolver(p)
	cfg.AnswerCheck = answerCheck(unchecked)
	res, err := agentloop.New(cfg).Run(context.Background(), agentloop.RunRequest{SessionID: "s1", Message: "go"})
	if err != nil {
		t.Fatal(err)
	}
	return fake, dir, res
}

func TestAnAnswerAfterAnUncheckedChangeGoesBackOnce(t *testing.T) {
	fake, _, res := codingRun(t,
		script(`log(exec(["true"]).code)`),
		script(`writeFile("a.go", ""); answer("tests pass")`),
		script(`answer("tests really pass")`))
	if res.FinalText != "tests really pass" {
		t.Errorf("answer %q: the first one was accepted", res.FinalText)
	}
	ms := fake.reqs[len(fake.reqs)-1].Messages
	want := "a.go changed after the last command you ran, so nothing has checked the files as they are now. If that can matter, run the check again and read its output; then answer."
	found := false
	for _, m := range ms {
		found = found || strings.Contains(m.Content, want)
	}
	if !found {
		t.Errorf("the model was not told what changed: %+v", ms)
	}
}

func TestAnAnswerAfterACheckedChangeStands(t *testing.T) {
	fake, _, res := codingRun(t,
		script(`writeFile("a.go", "x"); log(exec(["true"]).code)`),
		script(`answer("done")`))
	if res.FinalText != "done" || len(fake.reqs) != 2 {
		t.Errorf("answer %q after %d calls, want it accepted on the second", res.FinalText, len(fake.reqs))
	}
}

func TestAnExistingFileIsNotOverwrittenUnread(t *testing.T) {
	_, dir, _ := codingRun(t,
		script(`try { writeFile("old.txt", "gone") } catch (e) { log(e.message) }`),
		script(`answer("ok")`))
	if got, _ := os.ReadFile(filepath.Join(dir, "old.txt")); string(got) != "precious" {
		t.Errorf("old.txt = %q: overwritten by a run that never read it", got)
	}
}

// On the tool channel many runs end in text. The same two gaps are there: a
// change nobody ran anything on, and a plan taken for an answer.
func TestATextEndingIsCheckedToo(t *testing.T) {
	w := &ext.ChangeWatch{}
	check := proseCheck(w, true)
	ask := func(text string) string {
		hint, err := check(context.Background(), agentloop.AnswerCheckInput{Answer: text})
		if err != nil {
			t.Fatal(err)
		}
		return hint
	}
	if hint := ask("All done."); hint != "" {
		t.Errorf("a finished run was held: %q", hint)
	}
	if hint := ask("Let's implement."); hint == "" {
		t.Error("a plan was taken for the answer")
	}
	w.Wrote(context.Background(), "a.go")
	if hint := ask("All done."); !strings.Contains(hint, "a.go") {
		t.Errorf("hint = %q, want the unchecked file", hint)
	}
}
