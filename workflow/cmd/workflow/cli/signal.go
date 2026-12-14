package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/mind-vm/thinking-core/workflow"
)

const signalUsage = `usage: workflow signal --tenant ID (--instance ID | --workflow X --key K) NAME [payload.json]
                       [--idempotency-key K]

Sends a signal to a live workflow instance: the instance by its id, or by the
business key it was started with (POST /v1/agents "key"). payload.json is a
JSON object (- reads stdin); without one the payload is {}. Retrying with the
same --idempotency-key sends the signal once.

flags:
`

// runSignal sends one signal straight through the engine, like the other
// administrative commands: the person at the terminal holds the database URL,
// which is more than the tenant token the API route would ask for.
func runSignal(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := newFlags("signal", stderr)
	fs.Usage = func() { fmt.Fprint(stderr, signalUsage); fs.PrintDefaults() }
	tenant := fs.String("tenant", "", "tenant id")
	instance := fs.String("instance", "", "instance id")
	wf := fs.String("workflow", "", "workflow definition id (with --key)")
	key := fs.String("key", "", "the business key of the instance (with --workflow)")
	idem := fs.String("idempotency-key", "", "makes a retry of this send the same signal")

	// The name and payload file come before or after the flags: the usage
	// line puts them in the middle, and flag stops at the first of them.
	var pos []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	if *tenant == "" || len(pos) < 1 || len(pos) > 2 {
		return errors.New(signalUsage[:len(signalUsage)-len("\nflags:\n")])
	}
	var payload json.RawMessage
	if len(pos) == 2 {
		var raw []byte
		var err error
		if pos[1] == "-" {
			if stdin == nil {
				stdin = os.Stdin
			}
			raw, err = io.ReadAll(stdin)
		} else {
			raw, err = os.ReadFile(pos[1])
		}
		if err != nil {
			return err
		}
		payload = raw
	}
	eng, closeFn, err := adminEngine(ctx)
	if err != nil {
		return err
	}
	defer closeFn()
	sig, err := eng.Signal(ctx, *tenant, workflow.SignalSpec{
		InstanceID: *instance, Definition: *wf, Key: *key, Name: pos[0], Payload: payload,
		IdempotencyKey: *idem, By: workflow.Actor{Name: "cli", Admin: true}})
	if err != nil {
		return err
	}
	switch {
	case sig.Duplicate:
		fmt.Fprintf(stdout, "signal %s to %s: already sent (id %d), nothing sent again\n", sig.Name, sig.InstanceID, sig.ID)
	case sig.Delivered:
		fmt.Fprintf(stdout, "signal %s delivered to %s (id %d): the instance is woken\n", sig.Name, sig.InstanceID, sig.ID)
	default:
		fmt.Fprintf(stdout, "signal %s buffered for %s (id %d): the instance takes it at its next signal(%q)\n", sig.Name, sig.InstanceID, sig.ID, sig.Name)
	}
	return nil
}
