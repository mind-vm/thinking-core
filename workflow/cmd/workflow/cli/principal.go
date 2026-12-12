package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

// runPrincipal manages the principals of a tenant: people who decide
// approvals under their own token instead of sharing the tenant's.
func runPrincipal(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	const use = "usage: workflow principal create --tenant ID --name NAME --roles a,b | principal revoke --tenant ID --name NAME"
	if len(args) == 0 || (args[0] != "create" && args[0] != "revoke") {
		return errors.New(use)
	}
	fs := newFlags("principal "+args[0], stderr)
	tenant := fs.String("tenant", "", "tenant id")
	name := fs.String("name", "", "principal name")
	roles := fs.String("roles", "", "comma-separated roles (create only)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *tenant == "" || *name == "" {
		return fmt.Errorf("principal %s needs --tenant and --name", args[0])
	}
	eng, closeFn, err := adminEngine(ctx)
	if err != nil {
		return err
	}
	defer closeFn()
	if args[0] == "revoke" {
		if err := eng.RevokePrincipal(ctx, *tenant, *name); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "principal %s revoked\n", *name)
		return nil
	}
	var rs []string
	for _, r := range strings.Split(*roles, ",") {
		if r = strings.TrimSpace(r); r != "" {
			rs = append(rs, r)
		}
	}
	p, token, err := eng.CreatePrincipal(ctx, *tenant, *name, rs)
	if err != nil {
		return err
	}
	// Same shape as tenant create: the token alone on stdout for a script.
	fmt.Fprintf(stderr, "principal %s created (id %s, roles %v). The token below is shown once: only its hash is stored.\n", p.Name, p.ID, p.Roles)
	fmt.Fprintf(stdout, "id=%s\ntoken=%s\n", p.ID, token)
	return nil
}
