package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// runInbound manages the secret a third party signs its calls with. The value
// is printed once, by rotate, and never by list.
func runInbound(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	const usage = "usage: workflow inbound secret rotate --tenant ID\n       workflow inbound secret list --tenant ID"
	if len(args) < 2 || args[0] != "secret" || (args[1] != "rotate" && args[1] != "list") {
		return errors.New(usage)
	}
	sub := args[1]
	fs := newFlags("inbound secret "+sub, stderr)
	tenant := fs.String("tenant", "", "tenant id")
	if err := fs.Parse(args[2:]); err != nil {
		return err
	}
	if *tenant == "" {
		return errors.New(usage)
	}
	eng, closeFn, err := adminEngine(ctx)
	if err != nil {
		return err
	}
	defer closeFn()
	if sub == "rotate" {
		s, value, err := eng.RotateInboundSecret(ctx, *tenant)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "secret id: %s\nsecret:    %s\n(shown once; the previous secret verifies for 24 hours more)\n", s.ID, value)
		return nil
	}
	list, err := eng.InboundSecrets(ctx, *tenant)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		fmt.Fprintln(stdout, "no inbound secrets: rotate one to accept signed webhooks")
	}
	for _, s := range list {
		exp := "current"
		if s.ExpiresAt != nil {
			exp = "expires " + s.ExpiresAt.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(stdout, "%s  created %s  %s\n", s.ID, s.CreatedAt.UTC().Format(time.RFC3339), exp)
	}
	return nil
}
