package agentloop_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
)

// told runs one script on the tool channel and returns the result the model
// reads. put(path) is a write that reports itself as the workspace's does.
func told(t *testing.T, js string) string {
	t.Helper()
	args, err := json.Marshal(map[string]string{"code": js})
	if err != nil {
		t.Fatal(err)
	}
	r := toolRig(
		llm.CompletionResponse{ToolCalls: call("a", string(args))},
		llm.CompletionResponse{ToolCalls: call("b", `{"code":"answer('done')"}`)},
	)
	r.cfg.SandboxBuilder = &agentloop.DefaultSandboxBuilder{Capabilities: []agentloop.Capability{{
		Name: "put", Description: "write", Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			var sb *sandbox.Sandbox
			return []sandbox.Pack{{
				Name:    "put",
				Install: func(s *sandbox.Sandbox) { sb = s },
				Funcs: []sandbox.FuncSpec{{Name: "put", Class: sandbox.Compute, Handler: func(c sandbox.Call) (any, error) {
					sb.Emit(sandbox.Event{Kind: sandbox.EventFileWrite, Summary: "wrote " + c.String(0)})
					return true, nil
				}}},
			}}, nil
		},
	}}}
	r.run(t, "go")
	msgs := r.last()
	return msgs[len(msgs)-1].Content
}

// "state is unchanged" was read as "nothing happened": a model wrote its files
// a second time, or went looking for them.
func TestAThrownScriptSaysWhatItHadDone(t *testing.T) {
	got := told(t, `put("a.go", "x"); put("b.go", "y"); throw new Error("late")`)
	if want := "(state is unchanged. Done before the error, and not undone: wrote a.go; wrote b.go. Fix and retry the rest.)"; !strings.Contains(got, want) {
		t.Errorf("got %s\nwant %s", got, want)
	}
	if got := told(t, `throw new Error("early")`); !strings.Contains(got, "(state is unchanged — fix and retry.)") {
		t.Errorf("nothing was done, got %s", got)
	}
}

// On the tool channel there is no reply text to put a fenced block in.
func TestTheBacktickHintFitsTheChannel(t *testing.T) {
	got := told(t, "put('a.go', `// the `Function` constructor`)")
	if !strings.Contains(got, "RETRY HINT: A backtick inside a template literal closes it early") || strings.Contains(got, "blocks[0]") {
		t.Errorf("got %s", got)
	}
}

func TestALineBreakThatWasMeantAsTwoCharactersIsNoticed(t *testing.T) {
	const notice = `NOTICE: a template literal in this script has line breaks and also \n`
	for name, tc := range map[string]struct {
		js   string
		want bool
	}{
		"both, written":     {"put('a.go', `a\nb := \"x\\n\"\n`)", true},
		"doubled":           {"put('a.go', `a\nb := \"x\\\\n\"\n`)", false},
		"only line breaks":  {"put('a.go', `a\nb\n`)", false},
		"only the escape":   {"put('a.go', `a\\nb\\n`)", false},
		"raw":               {"put('a.go', String.raw`a\nb := \"x\\n\"\n`)", false},
		"in a comment":      {"// `a\n//b\\n`\nput('a.go', 'x')", false},
		"nothing written":   {"log(`a\nb \\n`)", false},
		"joined by a quote": {"put('a.go', `a\n${['x'].join('\\n')}\n`)", false},
	} {
		if got := told(t, tc.js); strings.Contains(got, notice) != tc.want {
			t.Errorf("%s: noticed %v, want %v\n%s", name, !tc.want, tc.want, got)
		}
	}
}
