package agentlooptest

import (
	"context"
	"testing"

	"github.com/mind-vm/thinking-core/sandbox"
)

// GrantStoreHarness configures GrantStoreContract for one implementation.
type GrantStoreHarness struct {
	// NewStore returns a FRESH, empty GrantStore on each call.
	NewStore func() sandbox.GrantStore

	// EnsureSession is called once per session id before a grant is recorded
	// for it, for stores whose grants table has a foreign key to sessions.
	EnsureSession func(sessionID string)
}

// GrantStoreContract asserts the behaviour the sandbox's gate relies on from
// a sandbox.GrantStore: an approval is remembered for exactly the
// (session, function, key) it was given for and nothing wider, and recording
// it twice is harmless.
//
// The gate asks Granted before every approval it would otherwise put to a
// person, so a store that answers true too widely silently approves calls
// nobody saw, and one that forgets makes every call ask again.
func GrantStoreContract(t *testing.T, h GrantStoreHarness) {
	ctx := context.Background()
	ensure := func(ids ...string) {
		if h.EnsureSession == nil {
			return
		}
		for _, id := range ids {
			h.EnsureSession(id)
		}
	}
	k := func(sess, fn, key string) sandbox.GrantKey {
		return sandbox.GrantKey{Session: sess, Func: fn, Key: key}
	}

	t.Run("unknown key is not granted", func(t *testing.T) {
		st := h.NewStore()
		ensure(sessA)
		ok, err := st.Granted(ctx, k(sessA, "fetch", "example.com"))
		if err != nil || ok {
			t.Fatalf("Granted = %v, %v on an empty store", ok, err)
		}
	})

	t.Run("a grant is remembered", func(t *testing.T) {
		st := h.NewStore()
		ensure(sessA)
		if err := st.Grant(ctx, k(sessA, "fetch", "example.com"), "Allow the agent to access example.com?"); err != nil {
			t.Fatalf("Grant: %v", err)
		}
		ok, err := st.Granted(ctx, k(sessA, "fetch", "example.com"))
		if err != nil || !ok {
			t.Fatalf("Granted = %v, %v after Grant", ok, err)
		}
	})

	t.Run("a grant covers only its own session, function and key", func(t *testing.T) {
		st := h.NewStore()
		ensure(sessA, sessB)
		if err := st.Grant(ctx, k(sessA, "fetch", "example.com"), "q"); err != nil {
			t.Fatalf("Grant: %v", err)
		}
		for name, other := range map[string]sandbox.GrantKey{
			"another session":  k(sessB, "fetch", "example.com"),
			"another function": k(sessA, "workspace.write", "example.com"),
			"another key":      k(sessA, "fetch", "sub.example.com"),
			"an empty key":     k(sessA, "fetch", ""),
		} {
			if ok, err := st.Granted(ctx, other); err != nil || ok {
				t.Errorf("%s: Granted = %v, %v; a grant must not widen", name, ok, err)
			}
		}
	})

	t.Run("an empty key is a grant of its own", func(t *testing.T) {
		// MCP tools are approved as a whole: their key is "".
		st := h.NewStore()
		ensure(sessA)
		if err := st.Grant(ctx, k(sessA, "mcp.srv.tool", ""), "q"); err != nil {
			t.Fatalf("Grant: %v", err)
		}
		if ok, err := st.Granted(ctx, k(sessA, "mcp.srv.tool", "")); err != nil || !ok {
			t.Fatalf("Granted = %v, %v", ok, err)
		}
	})

	t.Run("granting twice is harmless", func(t *testing.T) {
		st := h.NewStore()
		ensure(sessA)
		for i := 0; i < 2; i++ {
			if err := st.Grant(ctx, k(sessA, "fetch", "example.com"), "q"); err != nil {
				t.Fatalf("Grant #%d: %v", i+1, err)
			}
		}
		if ok, _ := st.Granted(ctx, k(sessA, "fetch", "example.com")); !ok {
			t.Error("not granted after a repeated Grant")
		}
	})
}
