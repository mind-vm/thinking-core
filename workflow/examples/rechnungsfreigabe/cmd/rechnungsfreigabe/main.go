// Command rechnungsfreigabe is the workflow command with the example's three
// functions registered (createInvoice, zahlungsstatus, notify), backed by
// nothing but a printout. The stock binary has no host functions on purpose,
// so a definition that names them cannot be simulated or run with it:
//
//	go run ./examples/rechnungsfreigabe/cmd/rechnungsfreigabe simulate \
//	  --definitions examples/rechnungsfreigabe --scenario examples/rechnungsfreigabe/scenarios
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/mind-vm/thinking-core/workflow/cmd/workflow/cli"
	"github.com/mind-vm/thinking-core/workflow/examples/rechnungsfreigabe/host"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	caps, effects := host.New(host.Printing(os.Stderr))
	code := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr, cli.Options{Capabilities: caps, Effects: effects})
	stop()
	os.Exit(code)
}
