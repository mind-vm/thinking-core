// Command e2ebin is the workflow command with two counting capabilities
// added, for the restart end-to-end test. A handler appends a line to a file
// instead of bumping a counter, because the process it runs in is killed
// and the evidence has to outlive it.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
	"github.com/mind-vm/thinking-core/workflow/cmd/workflow/cli"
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

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	code := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr, cli.Options{Capabilities: map[string]agentloop.Capability{
		"countWrite": counting("countWrite", sandbox.Write),
		"countSend":  counting("countSend", sandbox.Irreversible),
	}})
	stop()
	os.Exit(code)
}
