package sandbox

import "context"

// AllowAll is the explicit fail-open Policy. Every call is allowed. Use it in
// tests and in the rare deployment that consciously wants ungated side
// effects — passing it is greppable and reviewable, unlike a nil-means-open
// default.
var AllowAll Policy = PolicyFunc(func(context.Context, Call) Decision { return Allow() })

// SetPolicy installs the Policy every gated call is decided by. Nil allows
// everything, which is what a bare sandbox in a test wants; agentloop installs
// DefaultPolicy when Config.Policy is nil.
func (s *Sandbox) SetPolicy(p Policy) {
	s.policy = p
}
