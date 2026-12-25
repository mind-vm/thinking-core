package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"time"

	"github.com/mind-vm/thinking-core/codeit/agent"
)

// promptCmd prints the whole system prompt as it would be sent now, from this
// workspace, with this model. It is how the prompt is read as a whole:
// it grows in many places, a line per pack, and no single file shows it.
func promptCmd(ctx context.Context, args []string, e env) int {
	var f runFlags
	fs := flag.NewFlagSet("codeit prompt", flag.ContinueOnError)
	fs.SetOutput(e.err)
	fs.StringVar(&f.model, "model", "", "the model the prompt is for (default: from the settings)")
	fs.StringVar(&f.language, "language", "", "javascript or python (default: from the settings)")
	fs.StringVar(&f.cwd, "cwd", "", "the workspace (default: the current directory)")
	headless := fs.Bool("headless", false, "as in `codeit run` without a terminal, where nobody can be asked")
	review := fs.Bool("review", false, "have a model read it as a developer who has to use it")
	by := fs.String("by", "", "the model that reviews (default: the one the prompt is for)")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 || *by != "" && !*review {
		fmt.Fprint(e.err, usage)
		return exitUsage
	}
	err := func() error {
		p, err := openPlace(f.cwd, e)
		if err != nil {
			return err
		}
		defer p.store.Close()
		s, err := p.flags(ctx, f, e)
		if err != nil {
			return err
		}
		// Not p.open: looking at the prompt starts no session and no trace.
		a, warnings, err := agent.New(agent.Config{
			Root: p.root, Home: p.home, SessionID: "prompt", Store: p.store, Model: s.model, Mode: s.mode, Language: cmp.Or(s.language, p.settings.Language), Attended: !*headless,
		})
		if err != nil {
			return err
		}
		defer a.Close()
		for _, w := range append(p.warnings, warnings...) {
			fmt.Fprintln(e.err, "codeit:", w)
		}
		if !*review {
			text, err := a.Prompt(ctx)
			if err != nil {
				return err
			}
			fmt.Fprint(e.out, text)
			fmt.Fprintf(e.err, "· %d characters, about %d tokens · %s\n", len(text), len(text)/4, s.model.ID)
			return nil
		}
		reader := s.model
		if *by != "" {
			if reader, err = p.settings.Resolve(*by, e.getenv); err != nil {
				return err
			}
		}
		fmt.Fprintf(e.err, "· %s reads the prompt …\n", reader.ID)
		start := time.Now()
		text, used, err := a.ReviewPrompt(ctx, reader)
		if err != nil {
			return err
		}
		fmt.Fprintln(e.out, text)
		fmt.Fprintf(e.err, "· in %d · out %d · %s\n", used.In, used.Out, time.Since(start).Round(time.Second))
		return nil
	}()
	if err != nil {
		fmt.Fprintln(e.err, "codeit:", err)
		return exitFailed
	}
	return exitOK
}
