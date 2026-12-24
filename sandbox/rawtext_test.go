package sandbox

import (
	"encoding/json"
	"strings"
	"testing"
)

// What stands between the marks arrives as it stands, whatever is in it, and
// the code around it runs.
func TestRawTextArrivesAsWritten(t *testing.T) {
	for name, text := range map[string]string{
		"backticks":        "var re = regexp.MustCompile(`-+`)\n",
		"escapes":          "fmt.Println(\"x\\n\\t\\\\\")\n",
		"substitutions":    "echo ${HOME} $(date) $1\n",
		"quotes":           "'a' \"b\" '''c''' \"\"\"d\"\"\" it's\n",
		"the word in text": "BEGIN\n  x;\nEND;\n  END\nTHE END\nENDING\n",
		"another block":    "cat <<<OTHER\nx\nOTHER\n",
		"comment marks":    "/* // `\n",
		"unicode":          "é \u2028 😀 <b>&amp;</b>\n",
		"blank lines":      "\n\na\n\n",
		"empty":            "",
	} {
		for form, script := range map[string]string{
			"argument": "const f = (p, s) => { state.got = s };\nf(\"a\", <<<END\n" + text + "END\n);\nstate.after = 1",
			"constant": "const s = <<<'END'\n" + text + "END\nstate.got = s; state.after = 1",
		} {
			_, ret, err := New().ExecuteTurn(script, nil)
			if err != nil {
				t.Errorf("%s, %s: %v", name, form, err)
				continue
			}
			var got struct {
				Got   string
				After int
			}
			if err := json.Unmarshal(ret, &got); err != nil {
				t.Fatal(err)
			}
			if got.Got != text || got.After != 1 {
				t.Errorf("%s, %s: got %q (after %d), want %q", name, form, got.Got, got.After, text)
			}
		}
	}
}

func TestTwoRawTextsInOneScript(t *testing.T) {
	_, ret, err := New().ExecuteTurn("state.a = [<<<A\n`1`\nA\n, <<<B\n`2`\nB\n].join('')", nil)
	if err != nil || string(ret) != "{\"a\":\"`1`\\n`2`\\n\"}" {
		t.Errorf("got %s, %v", ret, err)
	}
}

// <<< that is not code is not a block, before one as little as without one.
func TestRawTextMarkOutsideCodeStays(t *testing.T) {
	for _, before := range []string{
		"const s = `a\n<<<END\nx\nEND\n`;",
		"/*\n<<<END\n*/",
		"// <<<END\n",
		"const s = 'it\\'s <<<END';\n",
		"const s = /[/`]/.test('a') ? `${`<<<END\n`}` : 4 / 2;",
	} {
		if got, err := ExpandRawText(before); err != nil || got != before {
			t.Errorf("%q became %q, %v", before, got, err)
		}
		got, err := ExpandRawText(before + "\nf(<<<END\nraw\nEND\n)")
		if want := before + "\nf(\"raw\\n\"\n\n\n)"; err != nil || got != want {
			t.Errorf("got %q, %v\nwant %q", got, err, want)
		}
	}
}

// An error after a block has to point at the line its author wrote.
func TestRawTextKeepsLines(t *testing.T) {
	_, _, err := New().ExecuteTurn("const s = <<<END\na\nb\nEND\nnope()", nil)
	if err == nil || !strings.Contains(err.Error(), "<eval>:6:") { // 5, and the wrapper's line
		t.Errorf("got %v", err)
	}
}

func TestRawTextWithoutEnd(t *testing.T) {
	for _, script := range []string{
		"log(1);\nf(<<<END\na\n  END\n)",
		"log(1);\nf(<<<END\na\nEND);",
	} {
		logs, _, err := New().ExecuteTurn(script, nil)
		if err == nil || !strings.Contains(err.Error(), "Line 3:3 the text opened by <<<END has no end") || logs != "" {
			t.Errorf("got %q, %v", logs, err)
		}
	}
}
