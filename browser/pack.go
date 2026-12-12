package browser

import (
	"context"
	"fmt"
	"time"

	"github.com/mind-vm/thinking-core/sandbox"
)

// maxSleep caps browser.sleep(). A script that wants to wait longer
// than this for something wants waitVisible(), and an unbounded sleep
// is the easiest way for a turn to burn its whole execution budget
// doing nothing.
const maxSleep = 30 * time.Second

// Pack exposes a `browser` global that drives d, one page, one call at
// a time. Every primitive is synchronous: it returns when the browser
// has finished the step, so a script reads as a straight sequence of
// page actions.
//
// Every primitive is a gated function named "browser.<primitive>". goto is
// External with the URL as its target — sandbox.DefaultPolicy runs it
// through the same rules it applies to fetch, so an agent cannot reach a
// private address by opening it in a tab instead. Acting on the open page
// (click, type, eval, scroll and the mark variants) is External without a
// target, reading it is Read, and waiting or asking a vision model is
// Compute. Note that this gates navigation, not the page: a page the agent
// has been allowed to open can redirect itself, and browser.eval() can set
// location. Treat the allowlist as a statement about where the agent may
// steer, not as a network boundary.
//
// vision may be nil, in which case ask() and askMarks() are neither
// registered nor advertised; mark() works either way. ctx is the
// per-run context — it bounds every call and is what the driver aborts
// on when the turn ends.
func Pack(ctx context.Context, d Driver, vision Vision) sandbox.Pack {
	// marksValid records whether the ids from the last mark() still
	// resolve in the page. A navigation replaces the document and takes
	// the id→element map with it, so acting on a pre-goto id would hit
	// whatever now holds that number — an error is the only safe answer.
	marksValid := false
	hasVision := vision != nil

	var sb *sandbox.Sandbox
	fail := func(name string, err error) error {
		sb.Emit(sandbox.Event{
			Kind:    sandbox.EventError,
			Summary: "browser." + name + " failed",
			Detail:  err.Error(),
		})
		return fmt.Errorf("browser.%s: %w", name, err)
	}

	act := func(summary string) {
		sb.Emit(sandbox.Event{Kind: sandbox.EventBrowser, Summary: summary})
	}

	// evalVoid runs expr in the page and discards the result.
	evalVoid := func(name, expr string) error {
		if err := d.Eval(ctx, expr, nil); err != nil {
			return fail(name, err)
		}
		return nil
	}

	// requireMarks refuses to act on ids the page can no longer
	// resolve, with the fix in the message — the model recovers
	// by re-marking rather than by guessing.
	requireMarks := func(name string) error {
		if !marksValid {
			return fmt.Errorf(
				"browser.%s: no valid marks — call browser.mark() first (ids are renumbered by every mark() and dropped by goto())", name)
		}
		return nil
	}

	// need is the check every primitive shares, made before the policy so
	// that nobody is asked to approve a call with nothing to run on.
	need := func(name string, required ...argSpec) func(sandbox.Call) error {
		return func(c sandbox.Call) error {
			if d == nil {
				return fmt.Errorf("browser.%s: no browser driver configured", name)
			}
			for _, r := range required {
				v := c.Arg(r.index)
				if v == nil || (!r.number && c.String(r.index) == "") {
					return fmt.Errorf("browser.%s: %s is required", name, r.name)
				}
			}
			return nil
		}
	}
	spec := func(name string, class sandbox.Class, validate func(sandbox.Call) error, h func(sandbox.Call) (any, error)) sandbox.FuncSpec {
		// What the page says is whatever its author (or an injected ad)
		// wrote, so the functions that read it back into the script are
		// foreign text, and so are the vision answers (ask, askMarks), which
		// are derived from the page and can carry an injected address or
		// instruction; interaction functions only return an ack.
		_, foreign := map[string]bool{"text": true, "value": true, "eval": true, "ask": true, "askMarks": true}[name]
		fs := sandbox.FuncSpec{Name: "browser." + name, Class: class, Untrusted: foreign, Validate: validate, Handler: h}
		// A page is not something a pack can make up, so no browser function
		// has a default simulation: the scenario answers them, and an
		// unanswered one is a gap with this reason. Compute (sleep) touches no
		// page and needs no stance.
		if class != sandbox.Compute {
			fs.NoSimulation = "a page is not something a pack can make up; the scenario answers browser calls"
		}
		return fs
	}
	selector := argSpec{index: 0, name: "selector"}
	optNum := func(c sandbox.Call, i int) int { return c.Int(i, 0) }

	funcs := []sandbox.FuncSpec{
		func() sandbox.FuncSpec {
			sp := spec("goto", sandbox.External, need("goto", argSpec{index: 0, name: "url"}), func(c sandbox.Call) (any, error) {
				url := c.String(0)
				act("goto " + url)
				if err := d.Navigate(ctx, url); err != nil {
					return nil, fail("goto", err)
				}
				marksValid = false
				return nil, nil
			})
			sp.Targets = func(args []any) []string {
				if len(args) > 0 {
					if u, ok := args[0].(string); ok && u != "" {
						return []string{u}
					}
				}
				return nil
			}
			return sp
		}(),
		spec("click", sandbox.External, need("click", selector), func(c sandbox.Call) (any, error) {
			sel := c.String(0)
			act("click " + sel)
			if err := d.Click(ctx, sel); err != nil {
				return nil, fail("click", err)
			}
			return nil, nil
		}),
		spec("type", sandbox.External, need("type", selector), func(c sandbox.Call) (any, error) {
			sel, text := c.String(0), c.String(1)
			// The typed text stays out of the event: this is the
			// primitive that fills password and token fields.
			act(fmt.Sprintf("type %d chars into %s", len(text), sel))
			if err := d.SendKeys(ctx, sel, text); err != nil {
				return nil, fail("type", err)
			}
			return nil, nil
		}),
		spec("waitVisible", sandbox.Read, need("waitVisible", selector), func(c sandbox.Call) (any, error) {
			if err := d.WaitVisible(ctx, c.String(0)); err != nil {
				return nil, fail("waitVisible", err)
			}
			return nil, nil
		}),
		spec("waitReady", sandbox.Read, need("waitReady", selector), func(c sandbox.Call) (any, error) {
			if err := d.WaitReady(ctx, c.String(0)); err != nil {
				return nil, fail("waitReady", err)
			}
			return nil, nil
		}),
		spec("text", sandbox.Read, need("text", selector), func(c sandbox.Call) (any, error) {
			out, err := d.Text(ctx, c.String(0))
			if err != nil {
				return nil, fail("text", err)
			}
			return out, nil
		}),
		spec("value", sandbox.Read, need("value", selector), func(c sandbox.Call) (any, error) {
			out, err := d.Value(ctx, c.String(0))
			if err != nil {
				return nil, fail("value", err)
			}
			return out, nil
		}),
		spec("eval", sandbox.External, need("eval", argSpec{index: 0, name: "expression"}), func(c sandbox.Call) (any, error) {
			var out any
			if err := d.Eval(ctx, c.String(0), &out); err != nil {
				return nil, fail("eval", err)
			}
			return out, nil
		}),
		spec("scroll", sandbox.External, need("scroll"), func(c sandbox.Call) (any, error) {
			dx, dy := optNum(c, 0), optNum(c, 1)
			return nil, evalVoid("scroll", fmt.Sprintf("window.scrollBy(%d,%d)", dx, dy))
		}),
		func() sandbox.FuncSpec {
			sp := spec("sleep", sandbox.Compute, func(c sandbox.Call) error {
				if c.Arg(0) == nil {
					return fmt.Errorf("browser.sleep: ms is required")
				}
				return nil
			}, func(c sandbox.Call) (any, error) {
				ms := c.Int(0, 0)
				if ms <= 0 {
					return nil, nil
				}
				wait := time.Duration(ms) * time.Millisecond
				if wait > maxSleep {
					wait = maxSleep
				}
				timer := time.NewTimer(wait)
				defer timer.Stop()
				select {
				case <-timer.C:
				case <-ctx.Done():
					return nil, fmt.Errorf("browser.sleep: %w", ctx.Err())
				}
				return nil, nil
			})
			// A simulation runs on a virtual clock; waiting in wall time only slows
			// the run, and the real call returns nothing either way.
			sp.Simulate = func(sandbox.Call, *sandbox.SimState) (any, error) { return nil, nil }
			return sp
		}(),
		spec("mark", sandbox.Read, need("mark"), func(c sandbox.Call) (any, error) {
			var marks []Mark
			if err := d.Eval(ctx, somJS+";__som.install()", &marks); err != nil {
				return nil, fail("mark", err)
			}
			marksValid = true
			act(fmt.Sprintf("mark: %d interactive elements", len(marks)))
			return marksToJS(marks), nil
		}),
		spec("unmark", sandbox.Read, need("unmark"), func(c sandbox.Call) (any, error) {
			return nil, evalVoid("unmark", somJS+";__som.uninstall()")
		}),
		spec("clickMark", sandbox.External, need("clickMark", argSpec{index: 0, name: "id", number: true}), func(c sandbox.Call) (any, error) {
			id := c.Int(0, 0)
			if err := requireMarks("clickMark"); err != nil {
				return nil, err
			}
			act(fmt.Sprintf("clickMark %d", id))
			return nil, evalVoid("clickMark", fmt.Sprintf("%s;__som.click(%d)", somJS, id))
		}),
		spec("typeMark", sandbox.External, need("typeMark", argSpec{index: 0, name: "id", number: true}), func(c sandbox.Call) (any, error) {
			id, text := c.Int(0, 0), c.String(1)
			if err := requireMarks("typeMark"); err != nil {
				return nil, err
			}
			act(fmt.Sprintf("typeMark %d, %d chars", id, len(text)))
			// Focus through the mark map, then type through the
			// driver: keystrokes have to reach the page as real key
			// events, not as a value assignment a framework ignores.
			if err := evalVoid("typeMark", fmt.Sprintf("%s;__som.focus(%d)", somJS, id)); err != nil {
				return nil, err
			}
			if err := d.KeyEvent(ctx, text); err != nil {
				return nil, fail("typeMark", err)
			}
			return nil, nil
		}),
	}

	if hasVision {
		// ask and askMarks are Read, not Compute: they screenshot the open
		// page through the driver, so under "Compute runs real" a simulation
		// would reach a real browser. DefaultPolicy and the engine policy treat
		// Read and Compute alike, so the reclassification changes no verdict.
		funcs = append(funcs,
			spec("ask", sandbox.Read, need("ask", argSpec{index: 0, name: "question"}), func(c sandbox.Call) (any, error) {
				question := c.String(0)
				shot, err := d.Screenshot(ctx)
				if err != nil {
					return nil, fail("ask", err)
				}
				answer, err := vision(ctx, shot, question)
				if err != nil {
					return nil, fail("ask", err)
				}
				sb.Emit(sandbox.Event{
					Kind:    sandbox.EventBrowser,
					Summary: "browser.ask: " + question,
					Result:  answer,
				})
				return answer, nil
			}),
			spec("askMarks", sandbox.Read, need("askMarks", argSpec{index: 0, name: "question"}), func(c sandbox.Call) (any, error) {
				question := c.String(0)
				// Mark, capture, then strip the boxes before asking: the
				// model sees the marked page, the user's next frame is
				// clean, and the ids in the answer stay resolvable
				// because uninstall() keeps the element map.
				if err := evalVoid("askMarks", somJS+";__som.install()"); err != nil {
					return nil, err
				}
				marksValid = true
				shot, err := d.Screenshot(ctx)
				if err != nil {
					return nil, fail("askMarks", err)
				}
				if err := evalVoid("askMarks", somJS+";__som.uninstall()"); err != nil {
					return nil, err
				}
				answer, err := vision(ctx, shot, question)
				if err != nil {
					return nil, fail("askMarks", err)
				}
				sb.Emit(sandbox.Event{
					Kind:    sandbox.EventBrowser,
					Summary: "browser.askMarks: " + question,
					Result:  answer,
				})
				return answer, nil
			}),
		)
	}

	return sandbox.Pack{
		Name:        "browser",
		Description: "Drive a real browser — browser.goto/click/type/text, plus numbered Set-of-Marks navigation",
		Prompt:      buildPrompt(hasVision),
		HelpEntries: buildHelp(hasVision),
		Funcs:       funcs,
		Install:     func(s *sandbox.Sandbox) { sb = s },
	}
}

// argSpec is a required argument of a browser primitive.
type argSpec struct {
	index  int
	name   string
	number bool // a number counts as present even when it is 0
}

// marksToJS converts marks to plain maps so the sandbox runtime sees
// the lowercase key names the prompt documents, rather than the Go
// field names goja would otherwise expose.
func marksToJS(marks []Mark) []map[string]any {
	out := make([]map[string]any, 0, len(marks))
	for _, m := range marks {
		out = append(out, map[string]any{
			"id": m.ID, "tag": m.Tag, "role": m.Role, "name": m.Name,
			"x": m.X, "y": m.Y, "w": m.W, "h": m.H,
		})
	}
	return out
}
