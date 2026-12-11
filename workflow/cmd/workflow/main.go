// Command workflow runs the durable agent engine: the HTTP API, the workers
// that advance agents, and the few administrative commands around them.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/mind-vm/thinking-core/workflow/cmd/workflow/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr, cli.Options{})
	stop()
	os.Exit(code)
}
