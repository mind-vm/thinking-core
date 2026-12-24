package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/mind-vm/thinking-core/codeit/agent"
	"github.com/mind-vm/thinking-core/codeit/visible"
)

func isTerminal(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }

// showJSON writes each message as {"kind": …, "data": …}. Nobody can answer
// in this mode, so no Approval or Question arrives.
func showJSON(msgs <-chan agent.Msg, w io.Writer) (done agent.Done) {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	put := func(kind string, data any) { _ = enc.Encode(map[string]any{"kind": kind, "data": data}) }
	for m := range msgs {
		switch m := m.(type) {
		case agent.Event:
			put("event", m.RunEvent)
		case agent.Usage:
			put("usage", m)
		case agent.Done:
			done = m
			d := map[string]any{"status": m.Result.Status, "session": m.Result.SessionID, "answer": m.Result.FinalText, "tokens": m.Tokens}
			if m.Err != nil {
				d["error"] = m.Err.Error()
			}
			if len(m.Unchecked) > 0 {
				d["unchecked"] = m.Unchecked
			}
			put("done", d)
		}
	}
	return done
}

// showText prints the work to stderr and the answer to stdout.
func showText(ctx context.Context, msgs <-chan agent.Msg, e env, session string) (done agent.Done) {
	start := time.Now()
	say := func(format string, args ...any) { fmt.Fprintf(e.err, format+"\n", args...) }
	keys := readLines(e.in, e.terminal)
	for m := range msgs {
		switch m := m.(type) {
		case agent.Event:
			showEvent(m, say)
		case agent.Approval:
			e.waiting(m.Question)
			m.Reply(askApproval(ctx, m, e.err, keys))
			e.waiting("")
		case agent.Question:
			e.waiting(m.Message)
			m.Reply(askQuestion(ctx, m, e.err, keys))
			e.waiting("")
		case agent.Done:
			done = m
		}
	}
	if done.Result.FinalText != "" {
		fmt.Fprintln(e.out, done.Result.FinalText)
	}
	if note := done.UncheckedNote(); note != "" {
		say("· %s", note)
	}
	t := done.Tokens
	say("· %s · %d calls · in %d (%d cached) · out %d · %s · session %s",
		done.Result.Status, t.Calls, t.In, t.Cached, t.Out, time.Since(start).Round(100*time.Millisecond), session)
	return done
}

func showEvent(m agent.Event, say func(string, ...any)) {
	m.Content = visible.Text(m.Content)
	switch m.Type {
	case "execute_js":
		say("\n▸ script\n%s", indent(m.Content))
	case "execute_js_result":
		if s := strings.TrimSpace(m.Content); s != "" {
			say("▸ result\n%s", indent(clipLines(s, 20)))
		}
	case "sandbox_event":
		kind, _ := m.Args["kind"].(string)
		switch kind {
		case "file_write":
			say("  ✎ %s", m.Content)
		case "exec":
			say("  $ %s", strings.TrimPrefix(m.Content, "exec: "))
		}
	case "warning", "error":
		say("  ! %s", m.Content)
	}
}

func askApproval(ctx context.Context, m agent.Approval, w io.Writer, keys <-chan string) agent.Answer {
	fmt.Fprintf(w, "\n%s? %s\n", showPreview(m.Preview), visible.Text(m.Question))
	for {
		fmt.Fprint(w, "  [y] once  [a] always  [n] no, or say what to do instead: ")
		line, ok := next(ctx, keys)
		if !ok {
			return agent.Answer{}
		}
		switch strings.ToLower(line) {
		case "y", "yes":
			return agent.Answer{Allow: true}
		case "a", "always":
			return agent.Answer{Allow: true, Always: true}
		case "n", "no":
			return agent.Answer{}
		case "":
			// An empty line is a slip, and must not decide anything.
		default:
			return agent.Answer{Reason: line}
		}
	}
}

func askQuestion(ctx context.Context, m agent.Question, w io.Writer, keys <-chan string) any {
	fmt.Fprintf(w, "\n? %s\n", visible.Text(m.Message))
	one := func(options []string) string {
		for i, o := range options {
			fmt.Fprintf(w, "  %d. %s\n", i+1, visible.Text(o))
		}
		for {
			fmt.Fprint(w, "  > ")
			line, ok := next(ctx, keys)
			if !ok || len(options) == 0 {
				return line
			}
			var n int
			if _, err := fmt.Sscanf(line, "%d", &n); err == nil && n >= 1 && n <= len(options) {
				return options[n-1]
			}
		}
	}
	switch m.InputType {
	case "confirm":
		return strings.HasPrefix(strings.ToLower(one(nil)), "y")
	case "choice":
		return one(m.Options)
	case "questions":
		out := map[string]any{}
		for _, q := range m.Questions {
			fmt.Fprintf(w, "  %s\n", visible.Text(q.Question))
			labels := make([]string, len(q.Options))
			for i, o := range q.Options {
				labels[i] = o.Label
			}
			if a := one(labels); q.MultiSelect {
				out[q.ID] = []string{a}
			} else {
				out[q.ID] = a
			}
		}
		return out
	}
	return one(nil)
}

// readLines reads the keyboard on the side, because a blocked read cannot be
// cancelled and Ctrl-C has to end a run that waits for an answer. Without a
// terminal nothing is read: stdin belongs to whoever called.
func readLines(r io.Reader, terminal bool) <-chan string {
	ch := make(chan string)
	if !terminal {
		close(ch)
		return ch
	}
	go func() {
		defer close(ch)
		s := bufio.NewScanner(r)
		for s.Scan() {
			ch <- strings.TrimSpace(s.Text())
		}
	}()
	return ch
}

func next(ctx context.Context, keys <-chan string) (string, bool) {
	select {
	case s, ok := <-keys:
		return s, ok
	case <-ctx.Done():
		return "", false
	}
}

// maxPreviewLines is how much of a change is printed. The whole of it would
// push the question it belongs to off the screen.
const maxPreviewLines = 80

func showPreview(p agent.Preview) string {
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, "  "+format+"\n", args...) }
	switch {
	case p.Path != "":
		state := ""
		if p.New {
			state = " (new file)"
		}
		line("%s%s  +%d −%d", visible.Text(p.Path), state, p.Added, p.Removed)
		n := 0
		for _, h := range p.Hunks {
			for i, l := range h.Lines {
				if n++; n > maxPreviewLines {
					continue
				}
				if i == 0 {
					line("%s", h.Header())
				}
				line("%c%s", l.Op, visible.Text(l.Text))
				if l.NoNewline {
					line("\\ no newline at the end")
				}
			}
		}
		if n > maxPreviewLines {
			line("… %d more lines are not shown", n-maxPreviewLines)
		}
	case p.Argv != nil:
		line("$ %s", visible.Text(p.Command()))
		if p.Cwd != "" {
			line("  in %s", visible.Text(p.Cwd))
		}
		for _, e := range p.Env {
			line("  with %s", visible.Text(e))
		}
		if p.Input != "" {
			b.WriteString(indent(indent("stdin:\n"+visible.Text(clipLines(p.Input, 20)))) + "\n")
		}
	case p.URL != "":
		line("%s %s", visible.Text(p.Method), visible.Text(p.URL))
		if p.Body != "" {
			b.WriteString(indent(visible.Text(clipLines(p.Body, 20))) + "\n")
		}
	case p.Args != "":
		b.WriteString(indent(visible.Text(clipLines(p.Args, 20))) + "\n")
	}
	if p.Note != "" {
		line("(%s)", visible.Text(p.Note))
	}
	return b.String()
}

func indent(s string) string { return "  " + strings.ReplaceAll(s, "\n", "\n  ") }

func clipLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) <= n {
		return s
	}
	return strings.Join(lines[:n], "\n") + fmt.Sprintf("\n… %d more lines", len(lines)-n)
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
