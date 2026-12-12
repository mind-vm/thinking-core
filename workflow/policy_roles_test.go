package workflow

import (
	"slices"
	"testing"
)

func TestApproverRoles(t *testing.T) {
	p := tenantPolicy{Approvers: []approverRule{
		{Functions: []string{"payment.create"}, Roles: []string{"finance"}},
		{Classes: []string{"irreversible"}, Roles: []string{"approver", "lead"}},
		{Classes: []string{"external"}, Roles: []string{"net"}},
	}}
	for _, tc := range []struct {
		fn, class string
		want      []string
	}{
		{"payment.create", "irreversible", []string{"finance"}}, // function rule listed first
		{"mail.send", "irreversible", []string{"approver", "lead"}},
		{"fetch", "external", []string{"net"}},
		{"x", "write", []string{"approver"}}, // no rule matches
	} {
		if got := p.approverRoles(tc.fn, tc.class); !slices.Equal(got, tc.want) {
			t.Errorf("%s/%s = %v, want %v", tc.fn, tc.class, got, tc.want)
		}
	}
	if got := (tenantPolicy{}).approverRoles("a", "b"); !slices.Equal(got, []string{"approver"}) {
		t.Errorf("no approvers key = %v, want [approver]", got)
	}
	// A rule with neither functions nor classes matches everything, so a
	// listed order matters: the catch-all decides before later rules.
	all := tenantPolicy{Approvers: []approverRule{{Roles: []string{"boss"}}, {Classes: []string{"irreversible"}, Roles: []string{"x"}}}}
	if got := all.approverRoles("a", "irreversible"); !slices.Equal(got, []string{"boss"}) {
		t.Errorf("catch-all = %v, want [boss]", got)
	}
}
