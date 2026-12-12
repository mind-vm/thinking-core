// Package host is the host side of the Rechnungsfreigabe example: the three
// functions its workflow calls and nothing else. A workflow can reach the
// world only through functions a host registered, so this is where "create an
// invoice", "ask the bank" and "send a mail" are defined, and where a real
// installation would plug in its accounting system, its bank and its mail
// server.
//
// Each takes a callback in Backend rather than a concrete system, so the
// package carries no mail, bank or database dependency, and the same
// functions serve the simulator (which never calls the backend), the
// end-to-end test (which records into files) and the demo binary (which
// prints).
package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow"
)

// Backend is what a real installation supplies. A nil field falls back to a
// harmless in-memory stand-in, so the example runs with nothing behind it.
type Backend struct {
	// CreateInvoice books an invoice and returns its number. The engine may
	// run it a second time for one call after a crash, so a real backend
	// should key on something stable (the customer and the order).
	CreateInvoice func(kunde string, betrag float64) (id string, err error)
	// Paid says whether the bank has seen the payment for an invoice.
	Paid func(id string) (bool, error)
	// Send delivers one mail. It runs after the phase that asked for it has
	// committed, at least once per call; key is the same for every attempt
	// of one call, so a mail server that can dedupe should.
	Send func(ctx context.Context, key, to, subject, body string) error
}

// New returns the capabilities and effects to hand to the engine, or to
// cli.Options.
func New(b Backend) (map[string]agentloop.Capability, map[string]workflow.Effect) {
	b = b.withDefaults()
	return map[string]agentloop.Capability{
		"createInvoice":  capability("createInvoice", createInvoice(b)),
		"zahlungsstatus": capability("zahlungsstatus", zahlungsstatus(b)),
	}, map[string]workflow.Effect{
		"notify": notify(b),
	}
}

func (b Backend) withDefaults() Backend {
	var mu sync.Mutex
	n := 0
	if b.CreateInvoice == nil {
		b.CreateInvoice = func(string, float64) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			n++
			return fmt.Sprintf("R-%04d", n), nil
		}
	}
	if b.Paid == nil {
		b.Paid = func(string) (bool, error) { return false, nil }
	}
	if b.Send == nil {
		b.Send = func(context.Context, string, string, string, string) error { return nil }
	}
	return b
}

// Printing is a Backend that writes what it does to w, for the demo binary:
// the point of the example is the workflow, not an invoice system.
func Printing(w io.Writer) Backend {
	var mu sync.Mutex
	n := 0
	return Backend{
		CreateInvoice: func(kunde string, betrag float64) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			n++
			id := fmt.Sprintf("R-%04d", n)
			fmt.Fprintf(w, "rechnung %s: %s, %.2f EUR\n", id, kunde, betrag)
			return id, nil
		},
		// Nobody pays in a demo, so the reminder is what the example shows.
		Paid: func(string) (bool, error) { return false, nil },
		Send: func(_ context.Context, key, to, subject, _ string) error {
			fmt.Fprintf(w, "mail %s an %s: %s\n", key, to, subject)
			return nil
		},
	}
}

func capability(name string, spec sandbox.Pack) agentloop.Capability {
	return agentloop.Capability{
		Name:        name,
		Description: spec.Description,
		Build:       func(agentloop.BuildContext) ([]sandbox.Pack, error) { return []sandbox.Pack{spec}, nil },
	}
}

// number reads a JSON number the way goja exports one: an integral value is
// an int64, a fractional one a float64.
func number(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}

func createInvoice(b Backend) sandbox.Pack {
	const prompt = `declare function createInvoice(k: { kunde: string, betrag: number }): { id: string };`
	return sandbox.Pack{
		Name:        "createInvoice",
		Description: "books an invoice for a customer and returns its number",
		Prompt:      prompt,
		Funcs: []sandbox.FuncSpec{{
			Name: "createInvoice",
			// Write, not Irreversible: the invoice can be cancelled by a
			// credit note. The mail that carries it cannot be taken back,
			// and that is the Effect.
			Class: sandbox.Write,
			// Validate runs before anybody is asked, so a malformed
			// classification fails here and nobody approves a call that was
			// going to throw.
			Validate: func(c sandbox.Call) error {
				_, _, err := invoiceArgs(c)
				return err
			},
			Handler: func(c sandbox.Call) (any, error) {
				kunde, betrag, err := invoiceArgs(c)
				if err != nil {
					return nil, err
				}
				id, err := b.CreateInvoice(kunde, betrag)
				if err != nil {
					return nil, err
				}
				return map[string]any{"id": id}, nil
			},
			// A simulated invoice exists only in the run's own state, so a
			// scenario can read back what the workflow booked.
			Simulate: func(c sandbox.Call, st *sandbox.SimState) (any, error) {
				kunde, betrag, err := invoiceArgs(c)
				if err != nil {
					return nil, err
				}
				id := fmt.Sprintf("R-%04d", st.Next("rechnung"))
				if err := st.Put("rechnung/"+id, map[string]any{"kunde": kunde, "betrag": betrag}); err != nil {
					return nil, err
				}
				return map[string]any{"id": id}, nil
			},
		}},
	}
}

func invoiceArgs(c sandbox.Call) (string, float64, error) {
	m := c.Map(0)
	kunde, _ := m["kunde"].(string)
	betrag, ok := number(m["betrag"])
	switch {
	case m == nil:
		return "", 0, errors.New("createInvoice takes the classification: { kunde, betrag }")
	case strings.TrimSpace(kunde) == "":
		return "", 0, errors.New("createInvoice: kunde is missing")
	case !ok || betrag <= 0:
		return "", 0, errors.New("createInvoice: betrag must be a number above zero")
	}
	return kunde, betrag, nil
}

func zahlungsstatus(b Backend) sandbox.Pack {
	const prompt = `declare function zahlungsstatus(rechnung: string): { bezahlt: boolean };`
	return sandbox.Pack{
		Name:        "zahlungsstatus",
		Description: "asks the bank whether an invoice has been paid",
		Prompt:      prompt,
		Funcs: []sandbox.FuncSpec{{
			Name:  "zahlungsstatus",
			Class: sandbox.Read,
			Validate: func(c sandbox.Call) error {
				if c.String(0) == "" {
					return errors.New("zahlungsstatus takes the invoice number")
				}
				return nil
			},
			Handler: func(c sandbox.Call) (any, error) {
				paid, err := b.Paid(c.String(0))
				if err != nil {
					return nil, err
				}
				return map[string]any{"bezahlt": paid}, nil
			},
			// A simulation never asks a real bank, and the bank is the one
			// part of this world a scenario must be able to change its mind
			// about, so the scenario answers (functions: zahlungsstatus).
			NoSimulation: "the payment status is the bank's own data; a scenario states it",
		}},
	}
}

// notify is an Effect: the mail goes out only after the phase that asked for
// it has committed, so a phase that dies sends nothing and a retried one
// sends once.
func notify(b Backend) workflow.Effect {
	return workflow.Effect{
		Class:  sandbox.Irreversible,
		Prompt: `declare function notify(to: string, betreff: string, text: string): void;`,
		// The address is where the mail goes: it is what the taint check
		// compares with text a person wrote.
		Targets: func(args []any) []string {
			if len(args) > 0 {
				if to, ok := args[0].(string); ok {
					return []string{to}
				}
			}
			return nil
		},
		Validate: func(c sandbox.Call) error {
			if !strings.Contains(c.String(0), "@") {
				return fmt.Errorf("notify: %q is not an e-mail address", c.String(0))
			}
			if c.String(1) == "" {
				return errors.New("notify: the subject is empty")
			}
			return nil
		},
		Deliver: func(ctx context.Context, d workflow.Delivery) error {
			var args []string
			if err := json.Unmarshal(d.Args, &args); err != nil || len(args) < 3 {
				return workflow.Permanent(fmt.Errorf("notify: unreadable arguments %s", d.Args))
			}
			return b.Send(ctx, d.Key, args[0], args[1], args[2])
		},
	}
}
