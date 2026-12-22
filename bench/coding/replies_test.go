package coding

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRepliesJudgesATapeOffline(t *testing.T) {
	dir := t.TempDir()
	tapes := filepath.Join(dir, "tapes", "m")
	if err := os.MkdirAll(tapes, 0o755); err != nil {
		t.Fatal(err)
	}
	req := `"request":{"messages":[{"role":"system","content":"declare function readFile(path: string): string;"}]}`
	lines := []string{
		`{"seq":1,` + req + `,"response":{"content":"` + "```javascript\\nlog(1)\\n```" + `","output_tokens":5}}`,
		`{"seq":2,` + req + `,"response":{"content":"<tool_call>readFile(\"a.go\")</tool_call>","output_tokens":6}}`,
		`{"seq":3,` + req + `,"response":{"content":"` + "```javascript\\n// earlier turn, body omitted: its logs are not shown\\n```" + `","output_tokens":7}}`,
		`{"seq":4,` + req + `,"response":{"content":"All tests pass.","output_tokens":8}}`,
		`{"seq":5,` + req + `,"error":{"message":"502"}}`,
		`{"seq":6,"requ`, // a run still writing
	}
	if err := os.WriteFile(filepath.Join(tapes, "t-1.jsonl"), []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	rs, err := Replies(dir)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	WriteReplies(&b, rs)
	want := `| model | script | adapted | copied | lost | output tokens copied+lost |
|---|---:|---:|---:|---:|---:|
| m | 1 | 1 | 1 | 1 | 15 |

copied m/t-1.jsonl call 3: "` + "```javascript\\n// earlier turn, body omitted: its logs are not shown\\n```" + `"
lost m/t-1.jsonl call 4: "All tests pass."
`
	if b.String() != want {
		t.Errorf("got\n%s\nwant\n%s", b.String(), want)
	}
}
