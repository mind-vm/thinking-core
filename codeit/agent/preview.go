package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mind-vm/thinking-core/codeit/diff"
	"github.com/mind-vm/thinking-core/ext"
	"github.com/mind-vm/thinking-core/sandbox"
)

// Preview is what a call would do, for the person deciding about it. Which
// fields are set follows from the call: a file change has Path and Hunks, a
// command Argv, a request URL; anything else has only Args.
//
// The text in it was written by a model or comes from a file, so a host
// drawing it on a terminal has to make control characters visible.
type Preview struct {
	Path           string
	New            bool // the file does not exist yet
	Hunks          []diff.Hunk
	Added, Removed int

	Argv  []string
	Cwd   string
	Env   []string // KEY=value, sorted
	Input string

	Method, URL, Body string

	// Args are the call's arguments as JSON.
	Args string
	// Note says why there is less to see than expected.
	Note string
}

// Command is Argv on one line, quoted where an argument's edges would not be
// clear.
func (p Preview) Command() string {
	argv := make([]string, len(p.Argv))
	for i, a := range p.Argv {
		argv[i] = a
		if len(p.Argv) > 1 && (a == "" || strings.ContainsAny(a, " \t\n\"'")) {
			argv[i] = strconv.Quote(a)
		}
	}
	return strings.Join(argv, " ")
}

// previewContext is how many unchanged lines surround a change.
const previewContext = 3

// maxPreviewBytes is what a file change is still compared at.
const maxPreviewBytes = 1 << 20

// preview works the change out again from the call's arguments and the file as
// it is now. It decides nothing: the handler checks the file once more when it
// writes, and fails if the text to replace is gone.
func preview(root *os.Root, name string, targets []string, args []any) Preview {
	arg := func(i int) string {
		if i < len(args) {
			s, _ := args[i].(string)
			return s
		}
		return ""
	}
	opts := func(i int) map[string]any {
		if i < len(args) {
			m, _ := args[i].(map[string]any)
			return m
		}
		return nil
	}
	switch name {
	case "writeFile", "editFile":
		if len(targets) == 0 {
			break
		}
		p := Preview{Path: targets[0]}
		b, err := root.ReadFile(p.Path)
		switch {
		case os.IsNotExist(err):
			p.New = true
		case err != nil:
			p.Note = "the file cannot be read: " + err.Error()
			return p
		}
		old := string(b)
		var next string
		if name == "writeFile" {
			// The gate has refused what FileText does by the time a person
			// is asked, but an empty preview must not pass for an empty file.
			var content any
			if len(args) > 1 {
				content = args[1]
			}
			if next, err = ext.FileText(content); err != nil {
				p.Note = "the new content cannot be shown: " + err.Error()
				return p
			}
		} else {
			n := 1
			if all, _ := opts(3)["all"].(bool); all {
				n = -1
			}
			next = strings.Replace(old, arg(1), arg(2), n)
		}
		switch {
		case len(old) > maxPreviewBytes || len(next) > maxPreviewBytes:
			p.Note = fmt.Sprintf("too large to compare: %d bytes become %d", len(old), len(next))
		case !text(old) || !text(next):
			p.Note = fmt.Sprintf("not a text file: %d bytes become %d", len(old), len(next))
		case old == next && !p.New:
			p.Note = "the file stays as it is"
		default:
			p.Hunks = diff.Texts(old, next, previewContext)
			p.Added, p.Removed = diff.Count(p.Hunks)
		}
		return p
	case "exec":
		p := Preview{Argv: argvOf(args)}
		if len(p.Argv) == 0 {
			p.Argv = []string{arg(0)} // the shell string form
			p.Note = "runs through a shell"
		}
		o := opts(1)
		p.Cwd, _ = o["cwd"].(string)
		p.Input, _ = o["input"].(string)
		env, _ := o["env"].(map[string]any)
		for k, v := range env {
			p.Env = append(p.Env, fmt.Sprintf("%s=%v", k, v))
		}
		slices.Sort(p.Env)
		return p
	case "fetch", "http":
		p := Preview{Method: "GET", URL: arg(0)}
		if name == "http" {
			if m, _ := opts(1)["method"].(string); m != "" {
				p.Method = strings.ToUpper(m)
			}
			p.Body, _ = opts(1)["body"].(string)
		}
		return p
	}
	b, err := json.MarshalIndent(args, "", "  ")
	if err != nil {
		return Preview{Note: "the arguments cannot be shown: " + err.Error()}
	}
	return Preview{Args: string(b)}
}

func text(s string) bool { return utf8.ValidString(s) && !strings.Contains(s, "\x00") }

func argvOf(args []any) []string {
	if len(args) == 0 {
		return nil
	}
	list, _ := args[0].([]any)
	out := make([]string, 0, len(list))
	for _, v := range list {
		out = append(out, fmt.Sprint(v))
	}
	return out
}

func (p *person) preview(c sandbox.Call) Preview {
	return preview(p.root, c.Name, c.Targets, c.Args)
}
