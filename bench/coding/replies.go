package coding

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/llm/tape"
)

// ReplyKind is what the loop would do with a recorded reply today.
type ReplyKind string

const (
	ReplyScript  ReplyKind = "script"  // carries a ```javascript block
	ReplyAdapted ReplyKind = "adapted" // native markup the adapter rewrites into one
	ReplyCopied  ReplyKind = "copied"  // repeats the placeholder of an elided script
	ReplyLost    ReplyKind = "lost"    // nothing to run: costs a correction, or the run
)

// Reply is one recorded reply, judged.
type Reply struct {
	Model, Tape  string
	Seq          int
	Kind         ReplyKind
	OutputTokens int
	Content      string
}

// Replies judges every reply on the tapes under dir with the parser and the
// adapter this binary was built with. A full measurement takes many minutes
// and mostly shows that a run went well; what a model sends that the harness
// cannot run is on the tapes already, so an adapter change is checked against
// all of it in seconds, with no provider.
func Replies(dir string) ([]Reply, error) {
	var out []Reply
	root := filepath.Join(dir, "tapes")
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(p) != ".jsonl" {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		rel, _ := filepath.Rel(root, p)
		r := bufio.NewReader(f)
		for {
			line, rerr := r.ReadBytes('\n')
			// A line without its newline is a call still being written.
			if rerr == io.EOF {
				return nil
			}
			if rerr != nil {
				return rerr
			}
			var e tape.Entry
			if err := json.Unmarshal(line, &e); err != nil {
				return fmt.Errorf("%s: %w", rel, err)
			}
			if e.Response == nil {
				continue
			}
			system := ""
			for _, m := range e.Request.Messages {
				if m.Role == "system" {
					system += m.Content + "\n"
				}
			}
			out = append(out, Reply{
				Model: filepath.Dir(rel), Tape: rel, Seq: int(e.Seq),
				Kind:         judgeReply(e.Response.Content, agentloop.FunctionsFromPrompt(system)),
				OutputTokens: e.Response.OutputTokens, Content: e.Response.Content,
			})
		}
	})
	return out, err
}

// judgeReply takes the loop's own steps in the loop's own order.
func judgeReply(reply string, fns agentloop.Functions) ReplyKind {
	if done, _ := agentloop.ExtractDoneMarker(reply); done {
		return ReplyScript
	}
	if js := agentloop.ExtractJSBlock(reply); js != "" {
		if strings.Contains(js, "earlier turn, body omitted") {
			return ReplyCopied
		}
		return ReplyScript
	}
	if out, ok := agentloop.NativeToolCalls.Adapt(reply, fns); ok && agentloop.ExtractJSBlock(out) != "" {
		return ReplyAdapted
	}
	return ReplyLost
}

// WriteReplies prints a count per model, then every reply that ran nothing.
func WriteReplies(w io.Writer, rs []Reply) {
	type tally struct{ n, tokens map[ReplyKind]int }
	by := map[string]tally{}
	for _, r := range rs {
		t, ok := by[r.Model]
		if !ok {
			t = tally{map[ReplyKind]int{}, map[ReplyKind]int{}}
			by[r.Model] = t
		}
		t.n[r.Kind]++
		t.tokens[r.Kind] += r.OutputTokens
	}
	models := make([]string, 0, len(by))
	for m := range by {
		models = append(models, m)
	}
	sort.Strings(models)
	fmt.Fprintln(w, "| model | script | adapted | copied | lost | output tokens copied+lost |")
	fmt.Fprintln(w, "|---|---:|---:|---:|---:|---:|")
	for _, m := range models {
		t := by[m]
		fmt.Fprintf(w, "| %s | %d | %d | %d | %d | %d |\n", m, t.n[ReplyScript], t.n[ReplyAdapted],
			t.n[ReplyCopied], t.n[ReplyLost], t.tokens[ReplyCopied]+t.tokens[ReplyLost])
	}
	fmt.Fprintln(w)
	for _, r := range rs {
		if r.Kind == ReplyCopied || r.Kind == ReplyLost {
			fmt.Fprintf(w, "%s %s call %d: %q\n", r.Kind, r.Tape, r.Seq, clip(r.Content, 160))
		}
	}
}
