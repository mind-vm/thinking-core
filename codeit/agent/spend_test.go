package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// ask runs one message and answers its questions in order. Every model call of
// the rig costs 110 tokens.
func (r *rig) ask(t *testing.T, msg string, answers ...string) (Done, []string) {
	t.Helper()
	ch, err := r.Run(context.Background(), msg)
	if err != nil {
		t.Fatal(err)
	}
	var asked []string
	var done Done
	for m := range ch {
		switch m := m.(type) {
		case Question:
			asked = append(asked, m.Message)
			if len(asked) > len(answers) {
				t.Errorf("unexpected question: %s", m.Message)
				m.Reply(stopIt)
				continue
			}
			m.Reply(answers[len(asked)-1])
		case Event:
			if m.Type == "error" {
				t.Errorf("an error event: %s", m.Content)
			}
		case Done:
			done = m
		}
	}
	return done, asked
}

func TestTokensAreAskedAboutAtDoublingSteps(t *testing.T) {
	var js []string
	for range 9 {
		js = append(js, `log(1)`)
	}
	r := newRig(t, ModeAuto, true, append(js, `answer("ok")`)...)
	r.cfg.AskTokens = 100
	// 110, 220, 440 and 880 are the first counts at or over 100, 200, 400, 800.
	done, asked := r.ask(t, "go", goOn, goOn, goOn, goOn)
	if done.Err != nil || done.Result.FinalText != "ok" || len(asked) != 4 {
		t.Errorf("%v, answer %q, asked %d times: %q", done.Err, done.Result.FinalText, len(asked), asked)
	}
}

// The script before the question has run. Stopping must keep its result, or
// the next message would run it again.
func TestStoppingAtTheQuestionKeepsTheWork(t *testing.T) {
	r := newRig(t, ModeAuto, true, `writeFile("new.txt", ["x"]); log("wrote it")`, `answer("next")`)
	r.cfg.AskTokens = 100
	done, asked := r.ask(t, "go", stopIt)
	if !errors.Is(done.Err, ErrStopped) || done.Result.Status != "stopped" || done.Tokens.Calls != 1 {
		t.Errorf("err %v, status %q, %d calls", done.Err, done.Result.Status, done.Tokens.Calls)
	}
	if len(asked) != 1 || !strings.Contains(asked[0], "in 1 steps, changed new.txt. Go on?") {
		t.Errorf("asked %q", asked)
	}
	r.cfg.AskTokens = 0
	if done, _ = r.ask(t, "go on"); done.Err != nil || done.Result.FinalText != "next" {
		t.Errorf("the next message: %v, %q", done.Err, done.Result.FinalText)
	}
	seen := 0
	for _, m := range r.model.reqs[len(r.model.reqs)-1].Messages {
		if m.Role == "user" && strings.Contains(m.Content, "wrote it") {
			seen++
		}
	}
	if seen != 1 {
		t.Errorf("the next message sees the script's result %d times, want once", seen)
	}
}

func TestNobodyIsAskedWithoutAPerson(t *testing.T) {
	r := newRig(t, ModeAuto, false, `log(1)`, `log(2)`, `answer("ok")`)
	r.cfg.AskTokens = 100
	if done, _ := r.ask(t, "go"); done.Err != nil || done.Result.FinalText != "ok" {
		t.Errorf("%v, %q", done.Err, done.Result.FinalText)
	}
	r = newRig(t, ModeAuto, false, `log(1)`, `log(2)`, `answer("ok")`)
	r.cfg.MaxTokens = 200
	if done, _ := r.ask(t, "go"); !errors.Is(done.Err, ErrMaxTokens) || done.Result.Status != "max_tokens" || done.Tokens.Calls != 2 {
		t.Errorf("err %v, status %q, %d calls", done.Err, done.Result.Status, done.Tokens.Calls)
	}
}

func TestTokenQuestion(t *testing.T) {
	got := tokenQuestion(Tokens{Calls: 34, In: 1_040_000, Cached: 980_000, Out: 12_000}, []string{"a.go", "b.go", "c.go", "d.go"})
	want := "This message has used 1.1M tokens so far (980k of them cached) in 34 steps, changed a.go, b.go, c.go and 1 more. Go on?"
	if got != want {
		t.Errorf("%q\nwant %q", got, want)
	}
	if got := tokenQuestion(Tokens{Calls: 2, In: 5000}, nil); !strings.Contains(got, "used 5k tokens") || !strings.Contains(got, "no file changed yet") {
		t.Errorf("%q", got)
	}
}
