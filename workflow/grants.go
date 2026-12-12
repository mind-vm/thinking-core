package workflow

import (
	"context"

	"github.com/mind-vm/thinking-core/sandbox"
)

// onceGrants makes an approval cover the one call it was given for, with one
// exception. A person who approved "send this mail" has not approved the next
// agent run's mail, yet the core's store keys a grant by session, function and
// arguments, so a persistent grant would let a later script (written by a
// model that has read attacker-controlled text in between) reuse it.
//
// The approved call itself never needs a grant row: the loop hands its own
// resolution back on every re-run of that script (Call.Resolved), which the
// gate consults before the store. The approvals table is the audit record.
//
// External is the exception, because its grant is a host and allowUrls
// approves hosts ahead of the calls that use them: allowUrls("x") and the
// fetch after it are two calls, so a one-time grant would ask again at the
// fetch it was meant to pre-authorise.
type onceGrants struct {
	store sandbox.GrantStore
	specs *specIndex
}

func (g onceGrants) Granted(ctx context.Context, k sandbox.GrantKey) (bool, error) {
	if !g.specs.reusable(k.Func) {
		return false, nil
	}
	return g.store.Granted(ctx, k)
}

func (g onceGrants) Grant(ctx context.Context, k sandbox.GrantKey, label string) error {
	if !g.specs.reusable(k.Func) {
		return nil
	}
	return g.store.Grant(ctx, k, label)
}
