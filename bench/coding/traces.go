package coding

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mind-vm/thinking-core/bench/trace"
	"github.com/mind-vm/thinking-core/llm/tape"
)

// WriteTraces renders every unsolved run of the measurement in dir as
// Markdown (dir/traces/...), with dir/failures.md as the index. It reads only
// results.jsonl and the tapes, so it also works on a measurement that was
// interrupted or made before traces existed. It returns how many it wrote.
func WriteTraces(dir string) (int, error) {
	data, err := os.ReadFile(filepath.Join(dir, "results.jsonl"))
	if err != nil {
		return 0, err
	}
	var bad []Result
	total := 0
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		var r Result
		if err := dec.Decode(&r); err == io.EOF {
			break
		} else if err != nil {
			return 0, fmt.Errorf("results.jsonl: %w", err)
		}
		total++
		if !r.Solved {
			bad = append(bad, r)
		}
	}
	sort.SliceStable(bad, func(i, j int) bool { return bad[i].Task < bad[j].Task })

	var index strings.Builder
	fmt.Fprintf(&index, "# Unsolved runs: %d of %d\n\n| task | model | status | why | calls | trace |\n|---|---|---|---|---:|---|\n", len(bad), total)
	for _, r := range bad {
		tapePath := r.Tape
		// A replay's results name the tape where the recording left it.
		if _, err := os.Stat(tapePath); err != nil {
			tapePath = filepath.Join(dir, r.Tape)
		}
		calls, err := tapeCalls(tapePath)
		if err != nil && !os.IsNotExist(err) {
			return 0, err
		}
		name := filepath.Join("traces", slug(r.Model), fmt.Sprintf("%s-%d.md", r.Task, r.Rep))
		var b bytes.Buffer
		if err := trace.WriteMarkdown(&b, fmt.Sprintf("%s, %s, run %d", r.Task, r.Model, r.Rep), []trace.Field{
			{Name: "Status", Value: r.Status}, {Name: "Why unsolved", Value: why(r)},
			{Name: "Answer (first 500 bytes)", Value: r.Answer}, {Name: "End of the test output after the run", Value: r.TestOutput + "\n"},
		}, calls); err != nil {
			return 0, err
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			return 0, err
		}
		if err := os.WriteFile(filepath.Join(dir, name), b.Bytes(), 0o644); err != nil {
			return 0, err
		}
		fmt.Fprintf(&index, "| %s | %s | %s | %s | %d | [run %d](%s) |\n", r.Task, r.Model, r.Status,
			strings.NewReplacer("|", "\\|", "\n", " ").Replace(clip(why(r), 160)), r.Calls, r.Rep, filepath.ToSlash(name))
	}
	return len(bad), os.WriteFile(filepath.Join(dir, "failures.md"), []byte(index.String()), 0o644)
}

func why(r Result) string {
	switch {
	case r.Error != "":
		return r.Error
	case !r.Untouched:
		return "changed protected files: " + strings.Join(r.Changed, ", ")
	default:
		return "said it was done, but the tests fail"
	}
}

func tapeCalls(path string) ([]trace.Call, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []trace.Call
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		if err == io.EOF {
			return out, nil // a last line without its newline was cut short
		}
		if err != nil {
			return nil, err
		}
		var e tape.Entry
		if err := json.Unmarshal(line, &e); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		c := trace.Call{Took: time.Duration(e.DurationMS) * time.Millisecond}
		for _, m := range e.Request.Messages {
			c.Messages = append(c.Messages, trace.Message{Role: m.Role, Content: m.Content})
		}
		if p := e.Response; p != nil {
			c.Reply, c.Reasoning, c.Finish, c.In, c.Out = p.Content, p.Reasoning, p.FinishReason, p.InputTokens, p.OutputTokens
		}
		if e.Error != nil {
			c.Error = e.Error.Message
		}
		out = append(out, c)
	}
}
