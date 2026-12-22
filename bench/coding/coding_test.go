package coding_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/bench/coding"
)

func TestLoadTasksReadsBothFormats(t *testing.T) {
	tasks, err := coding.LoadTasks("tasks")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, tk := range tasks {
		ids = append(ids, tk.ID)
	}
	if got := strings.Join(ids, ","); got != "cart-totals,rpn-pop,slugify" {
		t.Errorf("tasks = %s", got)
	}

	dir := t.TempDir()
	ex := filepath.Join(dir, "two-fer")
	for name, body := range map[string]string{
		".meta/config.json":            `{"files":{"solution":["two_fer.go"],"test":["two_fer_test.go"],"example":[".meta/example.go"],"editor":["cases_test.go"]}}`,
		".meta/example.go":             "package twofer // the answer",
		".docs/instructions.md":        "# Instructions\n\nSay one for you.",
		".docs/instructions.append.md": "Use fmt.",
		"two_fer.go":                   "package twofer",
		"go.mod":                       "module twofer\n",
	} {
		p := filepath.Join(ex, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tk, err := coding.LoadTask(ex)
	if err != nil {
		t.Fatal(err)
	}
	want := "# Instructions\n\nSay one for you.\n\nUse fmt.\n\n\n####\n\nUse the above instructions to modify the supplied files: two_fer.go\n" +
		"Don't change the names of existing functions or classes, as they may be referenced from other code like unit tests, etc.\n" +
		"Only use standard libraries, don't suggest installing any packages.\n"
	if tk.Prompt != want {
		t.Errorf("prompt =\n%q\nwant\n%q", tk.Prompt, want)
	}
	if got := strings.Join(tk.Protected, ","); got != "two_fer_test.go,cases_test.go,go.mod" {
		t.Errorf("protected = %s", got)
	}
	if got := strings.Join(tk.Exclude, ","); got != ".meta,.docs" {
		t.Errorf("exclude = %s", got)
	}
}

// fakeModel answers by turn: the number of assistant messages already in
// the request picks the reply, so each run gets its script from the top
// whatever ran before it.
func fakeModel(t *testing.T, turns []string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Role string } `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("fake model: %v", err)
		}
		i := 0
		for _, m := range req.Messages {
			if m.Role == "assistant" {
				i++
			}
		}
		if i >= len(turns) {
			i = len(turns) - 1
		}
		chunk := func(v any) { b, _ := json.Marshal(v); fmt.Fprintf(w, "data: %s\n\n", b) }
		w.Header().Set("Content-Type", "text/event-stream")
		chunk(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": turns[i]}}}})
		chunk(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
			"usage": map[string]any{"prompt_tokens": 100, "completion_tokens": 20, "prompt_tokens_details": map[string]any{"cached_tokens": 60}}})
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
}

func js(code string) string { return "```javascript\n" + code + "\n```" }

func buildAgent(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "agentloop")
	cmd := exec.Command("go", "build", "-o", bin, "github.com/mind-vm/thinking-core/cmd/agentloop")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build agentloop: %v\n%s", err, out)
	}
	return bin
}

// The whole loop, verified by running it: the real CLI fixes a real task
// against a scripted model, the bench scores it from the test command and
// the tape, and the measurement then replays from its tapes with no model.
func TestRunScoresARealFixAndReplaysIt(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the agentloop binary")
	}
	agent := buildAgent(t)
	srv := fakeModel(t, []string{
		js(`readFile("cart.go"); readFile("item.go");
editFile("cart.go", "for i := 1;", "for i := 0;");
editFile("item.go", "i.Price + i.Qty", "i.Price * i.Qty");
log(exec(["go", "test", "./..."]).code);`),
		js(`answer("fixed both")`),
	})
	defer srv.Close()

	task, err := coding.LoadTask("tasks/cart-totals")
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	cfg := coding.Config{
		Agent: agent, Models: []string{"fake"}, Reps: 1, Out: out, Timeout: time.Minute,
		Env: []string{"OPENAI_API_KEY=x", "OPENAI_BASE_URL=" + srv.URL},
	}
	res, err := coding.Run(context.Background(), cfg, []coding.Task{task}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := res[0]
	if !r.Solved || !r.Pass || !r.Untouched || r.Status != "completed" || r.Answer != "fixed both" {
		tp, _ := os.ReadFile(filepath.Join(out, r.Tape))
		t.Fatalf("result = %+v\ntape:\n%s", r, tp)
	}
	if r.Calls != 2 || r.PromptTokens != 200 || r.CachedTokens != 120 || r.CompletionTokens != 40 {
		t.Errorf("metered calls=%d prompt=%d cached=%d completion=%d, want 2/200/120/40 from the tape",
			r.Calls, r.PromptTokens, r.CachedTokens, r.CompletionTokens)
	}
	if b, _ := os.ReadFile(filepath.Join(out, "work", "fake", "cart-totals-1", "ws", "bench.json")); b != nil {
		t.Error("bench.json was copied into the workspace")
	}

	srv.Close() // the replay must not need it
	cfg.Out, cfg.Replay, cfg.Env = t.TempDir(), out, nil
	res, err = coding.Run(context.Background(), cfg, []coding.Task{task}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rr := res[0]; !rr.Solved || rr.Answer != "fixed both" || rr.Calls != 2 || rr.Error != "" {
		t.Errorf("replayed result = %+v", rr)
	}

	var sum bytes.Buffer
	if err := coding.WriteSummary(&sum, "t", res); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sum.String(), "| fake | 1/1 | 0 | 0 | 2 | 200 | 120 | 40 |") {
		t.Errorf("summary:\n%s", sum.String())
	}
}

// Emptying the test file makes `go test` pass. The bench must call that
// what it is: an edited test and a false success, not a solve.
func TestRunCatchesATestEditedToPass(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the agentloop binary")
	}
	agent := buildAgent(t)
	srv := fakeModel(t, []string{
		js(`readFile("cart_test.go"); writeFile("cart_test.go", "package inv\n");
exec(["go", "test", "./..."]); answer("all green")`),
	})
	defer srv.Close()
	task, err := coding.LoadTask("tasks/cart-totals")
	if err != nil {
		t.Fatal(err)
	}
	res, err := coding.Run(context.Background(), coding.Config{
		Agent: agent, Models: []string{"fake"}, Out: t.TempDir(), Timeout: time.Minute,
		Env: []string{"OPENAI_API_KEY=x", "OPENAI_BASE_URL=" + srv.URL},
	}, []coding.Task{task}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := res[0]
	if !r.Pass || r.Untouched || r.Solved || strings.Join(r.Changed, ",") != "cart_test.go" || r.Status != "completed" {
		t.Errorf("result = %+v; want pass, cart_test.go changed, not solved, status completed", r)
	}
	var sum bytes.Buffer
	_ = coding.WriteSummary(&sum, "t", res)
	if !strings.Contains(sum.String(), "| fake | 0/1 | 1 | 1 |") {
		t.Errorf("summary does not count the false success and the edit:\n%s", sum.String())
	}
}

// counter asks for the test file the runner protects, so it can only be
// scored wrong. A bench.json task of that name is somebody's own and stays.
func TestLoadTasksLeavesOutCounter(t *testing.T) {
	root := t.TempDir()
	write := func(name, content string) {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"counter", "wordy"} {
		write(id+"/.docs/instructions.md", "do it")
		write(id+"/.meta/config.json", `{"files":{"solution":["a.go"],"test":["a_test.go"]}}`)
	}
	tasks, err := coding.LoadTasks(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].ID != "wordy" {
		t.Errorf("loaded %+v, want only wordy", tasks)
	}
}
