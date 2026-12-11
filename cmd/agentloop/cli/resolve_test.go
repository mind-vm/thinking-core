package cli

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
)

func approvalSuspension(t *testing.T, question string) sandbox.Suspension {
	t.Helper()
	pl, _ := json.Marshal(sandbox.ApprovalPayload{Func: "writeFile", Class: "write", Question: question})
	return sandbox.Suspension{Reason: sandbox.SuspendApproval, Payload: pl, Call: sandbox.CallRef{Seq: 7, Index: 2, Name: "writeFile"}}
}

// --approve auto and deny keep answering "may I?" themselves, and prompt
// asks the person: the flags mean what they meant before approvals suspended.
func TestCLIResolverApproval(t *testing.T) {
	for _, tc := range []struct {
		mode  approvalMode
		input string
		want  agentloop.ResumeKind
	}{
		{approvalAuto, "", agentloop.ResumeGranted},
		{approvalDeny, "", agentloop.ResumeDenied},
		{approvalPrompt, "y\n", agentloop.ResumeGranted},
		{approvalPrompt, "n\n", agentloop.ResumeDenied},
	} {
		t.Run(string(tc.mode)+"/"+strings.TrimSpace(tc.input), func(t *testing.T) {
			p, out := prompterFor(t, tc.mode, tc.input)
			s := approvalSuspension(t, "Write b.txt?")
			r, err := cliResolver(p)(context.Background(), s)
			if err != nil {
				t.Fatal(err)
			}
			if r.Kind != tc.want || r.Call != s.Call {
				t.Errorf("got %+v, want kind %s at %+v", r, tc.want, s.Call)
			}
			if tc.mode == approvalPrompt && !strings.Contains(out.String(), "Write b.txt?") {
				t.Errorf("the question never reached the terminal: %q", out.String())
			}
		})
	}
}

// A prompt that cannot be read (EOF) denies with its error, so the script
// sees a catchable refusal as it did when the prompt's error was thrown.
func TestCLIResolverApprovalPromptFailureDenies(t *testing.T) {
	p, _ := prompterFor(t, approvalPrompt, "")
	r, err := cliResolver(p)(context.Background(), approvalSuspension(t, "Write?"))
	if err != nil {
		t.Fatal(err)
	}
	if r.Kind != agentloop.ResumeDenied || r.Reason == "" {
		t.Errorf("got %+v, want a denial carrying the read error", r)
	}
}

func TestCLIResolverInputAnswers(t *testing.T) {
	p, _ := prompterFor(t, approvalPrompt, "Ada\n")
	pl, _ := json.Marshal(sandbox.InputRequestData{InputType: "text", Message: "Name?"})
	s := sandbox.Suspension{Reason: sandbox.SuspendInput, Payload: pl, Call: sandbox.CallRef{Seq: 3, Index: 0, Name: "ask"}}
	r, err := cliResolver(p)(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if r.Kind != agentloop.ResumeAnswered || string(r.Value) != `"Ada"` {
		t.Errorf("got %+v", r)
	}
}

// Under auto a question has no answer the flag may give; the resolver fails
// rather than answering for the user.
func TestCLIResolverInputRefusesToGuessUnderAuto(t *testing.T) {
	p, _ := prompterFor(t, approvalAuto, "")
	pl, _ := json.Marshal(sandbox.InputRequestData{InputType: "confirm", Message: "Delete?"})
	_, err := cliResolver(p)(context.Background(), sandbox.Suspension{Reason: sandbox.SuspendInput, Payload: pl})
	if !errors.Is(err, errNoTerminal) {
		t.Errorf("err = %v, want errNoTerminal", err)
	}
}

func TestCLIResolverSleepDelegates(t *testing.T) {
	p, _ := prompterFor(t, approvalPrompt, "")
	pl, _ := json.Marshal(sandbox.SleepPayload{Ms: 1, Until: time.Now()})
	s := sandbox.Suspension{Reason: sandbox.SuspendSleep, Payload: pl, Call: sandbox.CallRef{Seq: 1}}
	r, err := cliResolver(p)(context.Background(), s)
	if err != nil || r.Kind != agentloop.ResumeWoke {
		t.Errorf("got %+v, %v", r, err)
	}
}

func TestCLIResolverStopsOnCancelledContext(t *testing.T) {
	p, _ := prompterFor(t, approvalAuto, "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := cliResolver(p)(ctx, approvalSuspension(t, "x")); err == nil {
		t.Error("a cancelled run was still asked")
	}
}

// execResolving runs code the way the loop does across suspensions: same
// replay cache, same Seq, resolutions accumulated by call index.
func execResolving(t *testing.T, sb *sandbox.Sandbox, resolve agentloop.Resolver, code string) string {
	t.Helper()
	cache := sandbox.NewMemoryCallCache()
	res := map[int]sandbox.Resolution{}
	for i := 0; i < 10; i++ {
		sb.SetSession(sandbox.Session{ID: "s1", Seq: 1})
		sb.SetReplayCache(cache)
		sb.SetResolutions(res)
		logs, _, err := sb.ExecuteTurnContext(context.Background(), code, nil)
		var susp *sandbox.Suspension
		if !errors.As(err, &susp) {
			if err != nil {
				t.Fatal(err)
			}
			return logs
		}
		r, err := resolve(context.Background(), *susp)
		if err != nil {
			t.Fatal(err)
		}
		res[susp.Call.Index] = sandbox.Resolution{Kind: string(r.Kind), Value: r.Value, Reason: r.Reason, At: time.Now()}
	}
	t.Fatal("never finished")
	return ""
}
