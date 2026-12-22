// Command probe measures one decision instead of a whole run: does a change to
// the system prompt or the API change what the model writes next?
//
// It takes recorded conversations (tapes, see llm/tape) at points where the
// model went on to call a given function, edits the system prompt as each
// variant says, asks for one reply, runs its script against a tree with
// harmless handlers and counts. Two dozen points and four variants take well
// under a minute, where full runs take minutes each and vary by a factor of
// five. What it cannot say is whether a run gets better; confirm that with a
// few full runs.
//
//	go run ./bench/cmd/probe -tapes 'traces/*.calls.jsonl' -tree CHECKOUT \
//	  -base-url https://api.melious.ai/v1 -key-env MELIOUS_API_KEY \
//	  -model glm-5.3-flash -at readFile -variants variants.json
//
// variants.json is a list of {"name", "replace": [[old, new], …]}; every old
// must occur in the system prompt. Small samples mislead: repeat a finding
// with other points (-skip) before believing it.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mind-vm/thinking-core/ext"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/llm/tape"
	"github.com/mind-vm/thinking-core/sandbox"
)

type variant struct {
	Name    string      `json:"name"`
	Replace [][2]string `json:"replace"`
}
type point struct {
	req llm.CompletionRequest
}
type outcome struct {
	reads, edits, calls    int
	lines                  int
	chars, in, cached, out int
	ms                     int64
	kind                   string
	js, err                string
}

func main() {
	tapes := flag.String("tapes", "", "tapes to take points from (a glob)")
	vf := flag.String("variants", "", "the variants (JSON)")
	kind := flag.String("at", "readFile", "take the calls whose recorded script has this")
	max := flag.Int("points", 24, "how many points")
	per := flag.Int("per-tape", 4, "at most this many from one tape")
	skip := flag.Int("skip", 0, "leave out this many matching calls of each tape first")
	tree := flag.String("tree", ".", "the files the scripts read, as they were when the tapes were recorded")
	model := flag.String("model", "", "the model")
	par := flag.Int("parallel", 8, "calls at once; too many and the provider refuses some")
	baseURL := flag.String("base-url", "", "OpenAI-wire endpoint")
	keyEnv := flag.String("key-env", "OPENAI_API_KEY", "variable with the key")
	show := flag.Bool("show", false, "print every script")
	flag.Parse()
	var vs []variant
	b, err := os.ReadFile(*vf)
	must(err)
	must(json.Unmarshal(b, &vs))
	client, err := llm.NewOpenAI(llm.Config{APIKey: os.Getenv(*keyEnv), BaseURL: *baseURL, ChatModel: *model})
	must(err)
	pts := points(*tapes, *kind, *skip, *per, *max)
	start := time.Now()
	res := make([][]outcome, len(vs))
	var wg sync.WaitGroup
	sem := make(chan struct{}, *par)
	for i, v := range vs {
		res[i] = make([]outcome, len(pts))
		for j, p := range pts {
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				res[i][j] = ask(client, *model, v, p, *tree)
			}()
		}
	}
	wg.Wait()
	fmt.Printf("%d points × %d variants in %s\n", len(pts), len(vs), time.Since(start).Round(time.Second))
	fmt.Printf("%-22s %5s %7s %7s %9s %7s %7s %7s %6s  %s\n", "variant", "n", "reads", "lines", ">1 read", "edits", "chars", "tokens", "sec", "kinds")
	for i, v := range vs {
		n, multi := 0, 0
		var reads, lines []int
		var sum outcome
		kinds := map[string]int{}
		for _, o := range res[i] {
			kinds[o.kind]++
			if o.err != "" {
				continue
			}
			n++
			sum.edits += o.edits
			sum.chars += o.chars
			sum.out += o.out
			sum.ms += o.ms
			if o.reads > 0 {
				reads = append(reads, o.reads)
				lines = append(lines, o.lines)
			}
			if o.reads > 1 {
				multi++
			}
		}
		sort.Ints(reads)
		t := 0
		for _, r := range reads {
			t += r
		}
		d, m := max1(len(reads)), 0
		if len(reads) > 0 {
			sort.Ints(lines)
			m = lines[len(lines)/2]
		}
		fmt.Printf("%-22s %5d %7.2f %7d %8.0f%% %7.2f %7d %7d %6.1f  %v\n", v.Name, n, float64(t)/float64(d), m, 100*float64(multi)/float64(d), float64(sum.edits)/float64(max1(n)), sum.chars/max1(n), sum.out/max1(n), float64(sum.ms)/float64(max1(n))/1000, kinds)
	}
	var in, cached, out int
	for _, os := range res {
		for _, o := range os {
			in, cached, out = in+o.in, cached+o.cached, out+o.out
		}
	}
	fmt.Printf("tokens: in %dk (%dk cached), out %dk\n", in/1000, cached/1000, out/1000)
	if *show {
		for j := range pts {
			for i, v := range vs {
				o := res[i][j]
				fmt.Printf("\n#%d %s [reads %d edits %d] %s\n%s\n", j, v.Name, o.reads, o.edits, o.err, clip(o.js, 500))
			}
		}
	}
}

func points(glob, kind string, skip, per, max int) []point {
	files, err := filepath.Glob(glob)
	must(err)
	sort.Strings(files)
	byTape := make([][]point, len(files))
	for i, f := range files {
		fh, err := os.Open(f)
		must(err)
		dec := json.NewDecoder(fh)
		seen := 0
		for dec.More() {
			var e tape.Entry
			must(dec.Decode(&e))
			if e.Response == nil || len(e.Request.Tools) == 0 || len(e.Response.ToolCalls) == 0 {
				continue
			}
			if !strings.Contains(e.Response.ToolCalls[0].Arguments, kind+"(") {
				continue
			}
			if seen++; seen <= skip {
				continue
			}
			r := llm.CompletionRequest{}
			for _, m := range e.Request.Messages {
				x := llm.Message{Role: m.Role, Content: m.Content, ToolCallID: m.ToolCallID}
				for _, c := range m.ToolCalls {
					x.ToolCalls = append(x.ToolCalls, llm.ToolCall(c))
				}
				r.Messages = append(r.Messages, x)
			}
			for _, t := range e.Request.Tools {
				r.Tools = append(r.Tools, llm.Tool(t))
			}
			byTape[i] = append(byTape[i], point{r})
			if len(byTape[i]) == per {
				break
			}
		}
		fh.Close()
	}
	var out []point
	for k := 0; k < per; k++ { // round robin, so a cut keeps every tape
		for _, ps := range byTape {
			if k < len(ps) && len(out) < max {
				out = append(out, ps[k])
			}
		}
	}
	return out
}

func ask(c llm.Client, model string, v variant, p point, tree string) (o outcome) {
	req := p.req
	req.Model = model
	req.Messages = append([]llm.Message(nil), req.Messages...)
	s := req.Messages[0].Content
	for _, r := range v.Replace {
		if !strings.Contains(s, r[0]) {
			return outcome{err: "the prompt lacks " + clip(r[0], 60), kind: "bad variant"}
		}
		s = strings.Replace(s, r[0], r[1], 1)
	}
	req.Messages[0].Content = s
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	start := time.Now()
	r, err := c.Stream(ctx, req, nil)
	o.ms = time.Since(start).Milliseconds()
	if err != nil {
		return outcome{err: err.Error(), kind: "error"}
	}
	o.in, o.cached, o.out = r.InputTokens, r.CachedTokens, r.OutputTokens
	if len(r.ToolCalls) == 0 {
		o.kind = "text"
		return o
	}
	var a struct{ Code string }
	_ = json.Unmarshal([]byte(r.ToolCalls[0].Arguments), &a)
	o.js, o.chars, o.kind = a.Code, len(a.Code), "script"
	count(&o, tree)
	return o
}

func count(o *outcome, tree string) {
	root, err := os.OpenRoot(tree)
	must(err)
	defer root.Close()
	pack := ext.WorkspacePack(context.Background(), root, ext.WorkspaceOptions{})
	for i := range pack.Funcs {
		f := &pack.Funcs[i]
		real := f.Handler
		switch f.Name {
		case "readFile":
			f.Handler = func(c sandbox.Call) (any, error) {
				o.reads++
				v, err := real(c)
				t, _ := v.(string)
				o.lines += strings.Count(t, "\n") + 1
				return v, err
			}
		case "readFiles":
			f.Handler = func(c sandbox.Call) (any, error) {
				l, _ := c.Arg(0).([]any)
				o.reads += max1(len(l))
				v, err := real(c)
				m, _ := v.(map[string]any)
				for _, x := range m {
					t, _ := x.(string)
					o.lines += strings.Count(t, "\n") + 1
				}
				return v, err
			}
		case "editFile", "writeFile":
			f.Validate = nil
			f.Handler = func(c sandbox.Call) (any, error) { o.edits++; return 1, nil }
		}
	}
	pack.Funcs = append(pack.Funcs, sandbox.FuncSpec{Name: "editFiles", Class: sandbox.Compute, Handler: func(c sandbox.Call) (any, error) {
		for _, v := range c.Map(0) {
			l, _ := v.([]any)
			if len(l) > 0 {
				if _, flat := l[0].(string); flat {
					o.edits++
					continue
				}
			}
			o.edits += len(l)
		}
		return map[string]any{}, nil
	}}, sandbox.FuncSpec{Name: "exec", Class: sandbox.Compute, Handler: func(c sandbox.Call) (any, error) {
		o.calls++
		return map[string]any{"code": 0, "stdout": "", "stderr": "", "timedOut": false}, nil
	}})
	sb := sandbox.New(pack)
	sb.SetPolicy(sandbox.AllowAll)
	sb.SetExecTimeout(5 * time.Second)
	if _, _, err := sb.ExecuteTurn(o.js, nil); err != nil && o.reads+o.edits+o.calls == 0 {
		o.kind, o.err = "failed", err.Error()
	}
}

func max1(n int) int {
	if n < 1 {
		return 1
	}
	return n
}
func clip(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
