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

// A backtick in the text cuts a template literal in two, and sometimes what is
// left still parses. It must not run: the first of these wrote NaN into a file.
func TestATemplateCutInTwoDoesNotRun(t *testing.T) {
	const refused = "this backtick ends a template literal, and the script then "
	for name, tc := range map[string]struct{ js, want string }{
		"minus":             {"put('a.go', `re := MustCompile(`-+`)\n`)", "calculates with it (-)"},
		"times":             {"put('a.md', `a `*` b`)", "calculates with it (*)"},
		"a class":           {"put('a.go', `re := MustCompile(`[a]`)`)", "uses it as the tag"},
		"a call":            {"put('a.md', `see `(a, b)``)", "uses it as the tag"},
		"a call at the end": {"put('a.md', `see `('a'))", "calls it like a function"},
		"doubled":           {"put('a.md', `a``b`)", "uses it as the tag"},
		"in a function":     {"const f = () => { return `a`-`b` }; put('a.go', f())", "calculates with it (-)"},

		"escaped":       {"put('a.go', `re := MustCompile(\\`-+\\`)\n`)", ""},
		"joined":        {"put('a.go', `a` + `b` + 1)", ""},
		"compared":      {"put('a.go', `a` < `b` || `a` === `b` ? `x` : `y`)", ""},
		"nested":        {"put('a.go', `a ${[1, 2].map(n => `<${n - 1}>`).join(`-`)} b`)", ""},
		"a method":      {"put('a.go', `a-b`.split(`-`).join(`*`))", ""},
		"raw":           {"put('a.go', String.raw`a` + String.raw`b`)", ""},
		"text about it": {"put('a.go', '`a`-`b`'); // `a`-`b`", ""},
	} {
		got := told(t, tc.js)
		if tc.want == "" {
			if strings.Contains(got, "Error") {
				t.Errorf("%s: a sound script was refused: %s", name, got)
			}
			continue
		}
		if !strings.Contains(got, refused+tc.want) || !strings.Contains(got, "Escape it as \\`") {
			t.Errorf("%s: got %s", name, got)
		}
		if !strings.Contains(got, "(state is unchanged — fix and retry.)") {
			t.Errorf("%s: the script ran before it was refused: %s", name, got)
		}
	}
}

// The place is the backtick to escape, in the script's own lines.
func TestTheCutTemplateIsShown(t *testing.T) {
	got := told(t, "const a = 1;\nput('a.go', `x\ny := `-+`\n`)")
	if want := "at line 3 of your script:\n  y := `-+`\n       ^"; !strings.Contains(got, want) || !strings.Contains(got, "Line 3:6") {
		t.Errorf("got %s\nwant %s", got, want)
	}
}

// The way out the hint names has to work, and the checks that read a script
// must not mistake raw text for its code.
func TestRawTextIsNotCheckedAsCode(t *testing.T) {
	got := told(t, "put('a.go', <<<END\nx := `a`-`b`\nfmt.Println(\"x\\n\")\nEND\n);\nlog('ran')")
	if !strings.HasPrefix(got, "ran") || strings.Contains(got, "NOTICE") || strings.Contains(got, "Error") {
		t.Errorf("got %s", got)
	}
	if got := told(t, "put('a.go', `a `b` c`)"); !strings.Contains(got, "between <<<END and a line that is only END") {
		t.Errorf("the hint does not name it: %s", got)
	}
	if got := told(t, "log(1);\nput('a.go', <<<END\nx"); !strings.Contains(got, "at line 2 of your script:\n  put('a.go', <<<END\n              ^") {
		t.Errorf("the open block is not shown: %s", got)
	}
}
