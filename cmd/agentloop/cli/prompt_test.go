package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/sandbox"
)

func TestResolveApprovalMode(t *testing.T) {
	cases := []struct {
		name        string
		requested   string
		hasTerminal bool
		want        approvalMode
		wantErr     bool
	}{
		{"default at a terminal", "", true, approvalPrompt, false},
		// The load-bearing default: an unattended run must fail closed
		// rather than block forever on an answer nobody will give.
		{"default with no terminal", "", false, approvalDeny, false},
		{"explicit auto", "auto", false, approvalAuto, false},
		{"explicit deny", "deny", true, approvalDeny, false},
		{"explicit prompt at a terminal", "prompt", true, approvalPrompt, false},
		// Stating an expectation the environment cannot meet is an error,
		// not something to silently downgrade.
		{"explicit prompt with no terminal", "prompt", false, "", true},
		{"nonsense", "maybe", true, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveApprovalMode(tc.requested, tc.hasTerminal)
			if tc.wantErr {
				if err == nil {
					t.Fatal("want an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveApprovalMode: %v", err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// prompterFor builds a prompter reading answers from input, writing its
// questions to the returned buffer.
func prompterFor(t *testing.T, mode approvalMode, input string) (*terminalPrompter, *bytes.Buffer) {
	t.Helper()
	out := &bytes.Buffer{}
	p := newTerminalPrompter(bufio.NewReader(strings.NewReader(input)), out, mode)
	return p, out
}

func TestConfirmAutoAndDenyDoNotAsk(t *testing.T) {
	for _, tc := range []struct {
		mode approvalMode
		want bool
	}{{approvalAuto, true}, {approvalDeny, false}} {
		t.Run(string(tc.mode), func(t *testing.T) {
			p, out := prompterFor(t, tc.mode, "")
			got, err := p.Request(sandbox.InputRequestData{InputType: "confirm", Message: "Allow example.com?"})
			if err != nil {
				t.Fatalf("Request: %v", err)
			}
			if got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
			if out.Len() != 0 {
				t.Errorf("%s must not ask anything, wrote %q", tc.mode, out.String())
			}
		})
	}
}

func TestConfirmReadsTheAnswer(t *testing.T) {
	cases := map[string]bool{
		"y\n": true, "Y\n": true, "yes\n": true, "YES\n": true,
		"n\n": false, "\n": false, "anything else\n": false,
	}
	for input, want := range cases {
		t.Run(strings.TrimSpace(input), func(t *testing.T) {
			p, out := prompterFor(t, approvalPrompt, input)
			got, err := p.Request(sandbox.InputRequestData{InputType: "confirm", Message: "Allow example.com?"})
			if err != nil {
				t.Fatalf("Request: %v", err)
			}
			if got != want {
				t.Errorf("input %q: got %v, want %v", input, got, want)
			}
			if !strings.Contains(out.String(), "Allow example.com?") {
				t.Errorf("the question should be shown, got %q", out.String())
			}
		})
	}
}

// End of input means nobody is going to answer. That is a failure to
// report, not a "no" to pass off as a considered refusal.
func TestConfirmWithNoAnswerAvailable(t *testing.T) {
	p, _ := prompterFor(t, approvalPrompt, "")
	_, err := p.Request(sandbox.InputRequestData{InputType: "confirm", Message: "Allow example.com?"})
	if !errors.Is(err, errNoTerminal) {
		t.Fatalf("got %v, want errNoTerminal", err)
	}
}

func TestChoicePrompt(t *testing.T) {
	q := sandbox.InputRequestData{InputType: "choice", Message: "Which?", Options: []string{"alpha", "beta", "gamma"}}

	t.Run("selects by number", func(t *testing.T) {
		p, out := prompterFor(t, approvalPrompt, "2\n")
		got, err := p.Request(q)
		if err != nil {
			t.Fatalf("Request: %v", err)
		}
		if got != "beta" {
			t.Errorf("got %v, want beta", got)
		}
		for _, opt := range q.Options {
			if !strings.Contains(out.String(), opt) {
				t.Errorf("every option should be shown, missing %q", opt)
			}
		}
	})

	t.Run("empty takes the first", func(t *testing.T) {
		p, _ := prompterFor(t, approvalPrompt, "\n")
		got, _ := p.Request(q)
		if got != "alpha" {
			t.Errorf("got %v, want alpha", got)
		}
	})

	t.Run("out of range is an error", func(t *testing.T) {
		p, _ := prompterFor(t, approvalPrompt, "9\n")
		if _, err := p.Request(q); err == nil {
			t.Error("want an error for a number outside the options")
		}
	})

	// auto and deny answer "may I?"; a choice is not that question.
	t.Run("not answerable without a terminal", func(t *testing.T) {
		for _, mode := range []approvalMode{approvalAuto, approvalDeny} {
			p, _ := prompterFor(t, mode, "")
			if _, err := p.Request(q); !errors.Is(err, errNoTerminal) {
				t.Errorf("%s: got %v, want errNoTerminal", mode, err)
			}
		}
	})
}

func TestTextPrompt(t *testing.T) {
	p, out := prompterFor(t, approvalPrompt, "the answer\n")
	got, err := p.Request(sandbox.InputRequestData{InputType: "text", Message: "Name?", Placeholder: "e.g. ada"})
	if err != nil {
		t.Fatalf("Request: %v", err)
	}
	if got != "the answer" {
		t.Errorf("got %q, want %q", got, "the answer")
	}
	if !strings.Contains(out.String(), "e.g. ada") {
		t.Errorf("the placeholder should be shown, got %q", out.String())
	}
}

func TestUnknownPromptType(t *testing.T) {
	p, _ := prompterFor(t, approvalPrompt, "\n")
	if _, err := p.Request(sandbox.InputRequestData{InputType: "captcha"}); err == nil {
		t.Error("want an error for an unrecognised prompt type")
	}
}

// The whole path a terminal answer takes: typed numbers and free text,
// through ask()'s check, into the script as labels.
func TestQuestionsInTheTerminal(t *testing.T) {
	p, out := prompterFor(t, approvalPrompt, "2\n1, 3\nBenelux\n")
	s := sandbox.New(sandbox.InputPack(p.questions()))
	_, ret, err := s.ExecuteTurn(`
var r = ask({type: "questions", message: "Report setup", questions: [
  {id: "period", header: "Period", question: "Which quarter?", options: [{label: "Q1", description: "Jan–Mar"}, {label: "Q2"}]},
  {id: "regions", question: "Which regions?", multiSelect: true, options: ["North", "South", "West"]},
  {id: "extra", question: "Anything else?", allowOther: true, options: ["No", "Yes"]}]});
state.r = r;`, nil)
	if err != nil {
		t.Fatalf("script: %v\n%s", err, out)
	}
	// Compared decoded: the answer object reaches JS from a Go map, so its
	// key order — which JSON.stringify keeps — is not fixed.
	var st struct {
		R map[string]any `json:"r"`
	}
	if err := json.Unmarshal(ret, &st); err != nil {
		t.Fatalf("state %s: %v", ret, err)
	}
	if got := fmt.Sprint(st.R); got != "map[extra:Benelux period:Q2 regions:[North West]]" {
		t.Errorf("state = %s", ret)
	}
	for _, want := range []string{"(1/3) Period — Which quarter?", "1) Q1 — Jan–Mar", "Choose one or more", "or type your own answer"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("terminal lacks %q:\n%s", want, out)
		}
	}
}

func TestQuestionsInTheTerminalRejectsAnOutOfRangeNumber(t *testing.T) {
	p, _ := prompterFor(t, approvalPrompt, "7\n")
	s := sandbox.New(sandbox.InputPack(p.questions()))
	_, _, err := s.ExecuteTurn(`ask({type: "questions", questions: [{id: "a", question: "?", options: ["x", "y"]}]})`, nil)
	if err == nil || !strings.Contains(err.Error(), "7 is not one of the 2 options") {
		t.Fatalf("got %v", err)
	}
}
