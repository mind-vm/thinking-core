// Command e2ebin is the workflow command with two counting capabilities
// and the Rechnungsfreigabe example's host added, for the restart end-to-end test. A handler appends a line to a file
// instead of bumping a counter, because the process it runs in is killed
// and the evidence has to outlive it.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow"
	"github.com/mind-vm/thinking-core/workflow/cmd/workflow/cli"
	"github.com/mind-vm/thinking-core/workflow/examples/rechnungsfreigabe/host"
)

func counting(name string, class sandbox.Class) agentloop.Capability {
	dir := os.Getenv("E2E_COUNT_DIR")
	return agentloop.Capability{
		Name:        name,
		Description: "records each real call of " + name,
		Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{{
				Name:        name,
				Description: "records each real call of " + name,
				Prompt:      "declare function " + name + "(arg: string): string;",
				Funcs: []sandbox.FuncSpec{{
					Name:  name,
					Class: class,
					Handler: func(c sandbox.Call) (any, error) {
						f, err := os.OpenFile(filepath.Join(dir, name+".log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
						if err != nil {
							return nil, err
						}
						defer f.Close()
						_, err = fmt.Fprintf(f, "%s\n", c.String(0))
						return "ok:" + c.String(0), err
					},
				}},
			}}, nil
		},
	}
}

// gate is a call that blocks forever unless E2E_GATE_OPEN is set, so a test
// can hold a phase in flight, kill the process, and let the next one through.
// It records that it was entered, as evidence the phase really was mid-call.
func gate() agentloop.Capability {
	dir := os.Getenv("E2E_COUNT_DIR")
	return agentloop.Capability{
		Name:        "gate",
		Description: "blocks until the process is started with E2E_GATE_OPEN",
		Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{{
				Name:        "gate",
				Description: "blocks until the process is started with E2E_GATE_OPEN",
				Prompt:      "declare function gate(arg: string): string;",
				Funcs: []sandbox.FuncSpec{{
					Name:  "gate",
					Class: sandbox.Write,
					Handler: func(c sandbox.Call) (any, error) {
						if err := os.WriteFile(filepath.Join(dir, "gate.entered"), nil, 0o644); err != nil {
							return nil, err
						}
						if os.Getenv("E2E_GATE_OPEN") == "" {
							select {}
						}
						return "open", nil
					},
				}},
			}}, nil
		},
	}
}

// rechnungsfreigabe is the example's host (createInvoice, zahlungsstatus,
// notify) with every effect written to a file, because the process may be
// killed and the evidence has to outlive it. notify.log holds one delivery key
// per line, as before. A file named "paid" in the directory is the bank having
// seen the payment: the test creates or removes it between instances.
func rechnungsfreigabe() (map[string]agentloop.Capability, map[string]workflow.Effect) {
	dir := os.Getenv("E2E_COUNT_DIR")
	appendLine := func(name, line string) error {
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = fmt.Fprintln(f, line)
		return err
	}
	return host.New(host.Backend{
		CreateInvoice: func(kunde string, betrag float64) (string, error) {
			if err := appendLine("createInvoice.log", fmt.Sprintf("%s:%.2f", strings.ReplaceAll(kunde, " ", "_"), betrag)); err != nil {
				return "", err
			}
			b, err := os.ReadFile(filepath.Join(dir, "createInvoice.log"))
			return fmt.Sprintf("R-%04d", strings.Count(string(b), "\n")), err
		},
		Paid: func(string) (bool, error) {
			_, err := os.Stat(filepath.Join(dir, "paid"))
			return err == nil, nil
		},
		Send: func(_ context.Context, key, to, subject, _ string) error {
			// The key alone on a line keeps count() honest; to and subject go
			// to a second file for the test, and for a person reading it
			// after a failure.
			if err := appendLine("notify.detail", to+"|"+subject); err != nil {
				return err
			}
			return appendLine("notify.log", key)
		},
	})
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	caps, effects := rechnungsfreigabe()
	caps["countWrite"] = counting("countWrite", sandbox.Write)
	caps["countSend"] = counting("countSend", sandbox.Irreversible)
	caps["gate"] = gate()
	code := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr, cli.Options{Capabilities: caps, Effects: effects})
	stop()
	os.Exit(code)
}
