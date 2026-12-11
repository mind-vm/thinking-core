package agentlooptest

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/mind-vm/thinking-core/sandbox"
)

// CallCacheHarness configures CallCacheContract for one implementation.
type CallCacheHarness struct {
	// NewCache returns a FRESH, empty CallCache on each call.
	NewCache func() sandbox.CallCache
}

// CallCacheContract asserts the behaviour a suspended script's replay relies
// on from a sandbox.CallCache: a record comes back exactly as it went in,
// under exactly the (session, seq, index) it was stored for, and Forget drops
// one script run and nothing else.
//
// The replay answers a re-run from these records instead of touching the
// world, so a cache that returns a record under the wrong key replays another
// call's result, one that loses an Err turns a failure into a success, and
// one that forgets too widely makes a mail go out twice.
func CallCacheContract(t *testing.T, h CallCacheHarness) {
	ctx := context.Background()
	key := func(sess string, seq int64, idx int) sandbox.CallKey {
		return sandbox.CallKey{Session: sess, Seq: seq, Index: idx}
	}
	rec := func(name, result string) sandbox.CallRecord {
		return sandbox.CallRecord{Name: name, ArgsHash: "h-" + name, Result: json.RawMessage(result)}
	}
	mustPut := func(t *testing.T, c sandbox.CallCache, k sandbox.CallKey, r sandbox.CallRecord) {
		t.Helper()
		if err := c.Put(ctx, k, r); err != nil {
			t.Fatalf("Put(%+v): %v", k, err)
		}
	}
	has := func(t *testing.T, c sandbox.CallCache, k sandbox.CallKey) bool {
		t.Helper()
		_, ok, err := c.Get(ctx, k)
		if err != nil {
			t.Fatalf("Get(%+v): %v", k, err)
		}
		return ok
	}

	t.Run("unknown key is a miss", func(t *testing.T) {
		c := h.NewCache()
		r, ok, err := c.Get(ctx, key(sessA, 1, 0))
		if err != nil || ok {
			t.Fatalf("Get = %+v, %v, %v on an empty cache", r, ok, err)
		}
	})

	t.Run("a record round-trips", func(t *testing.T) {
		c := h.NewCache()
		want := rec("fetch", `{"n":1}`)
		mustPut(t, c, key(sessA, 1, 0), want)
		got, ok, err := c.Get(ctx, key(sessA, 1, 0))
		if err != nil || !ok {
			t.Fatalf("Get = %v, %v after Put", ok, err)
		}
		if got.Name != want.Name || got.ArgsHash != want.ArgsHash || got.Err != "" {
			t.Errorf("got %+v, want %+v", got, want)
		}
		// Compared as JSON: a store may normalise whitespace or key order.
		var g, w any
		if json.Unmarshal(got.Result, &g) != nil || json.Unmarshal(want.Result, &w) != nil || !jsonEqual(g, w) {
			t.Errorf("Result = %s, want %s", got.Result, want.Result)
		}
	})

	t.Run("a recorded failure keeps its Err", func(t *testing.T) {
		c := h.NewCache()
		want := sandbox.CallRecord{Name: "fetch", ArgsHash: "h", Result: json.RawMessage(`null`), Err: "handler failed"}
		mustPut(t, c, key(sessA, 1, 0), want)
		got, ok, err := c.Get(ctx, key(sessA, 1, 0))
		if err != nil || !ok || got.Err != want.Err {
			t.Fatalf("Get = %+v, %v, %v; want Err %q", got, ok, err, want.Err)
		}
	})

	t.Run("a second Put overwrites the first", func(t *testing.T) {
		c := h.NewCache()
		mustPut(t, c, key(sessA, 1, 0), sandbox.CallRecord{Name: "a", ArgsHash: "1", Result: json.RawMessage(`1`), Err: "old"})
		mustPut(t, c, key(sessA, 1, 0), sandbox.CallRecord{Name: "b", ArgsHash: "2", Result: json.RawMessage(`2`)})
		got, ok, err := c.Get(ctx, key(sessA, 1, 0))
		if err != nil || !ok {
			t.Fatalf("Get = %v, %v", ok, err)
		}
		if got.Name != "b" || got.ArgsHash != "2" || got.Err != "" {
			t.Errorf("got %+v, want the second record only", got)
		}
	})

	t.Run("Seq and Index each separate records", func(t *testing.T) {
		c := h.NewCache()
		mustPut(t, c, key(sessA, 1, 0), rec("s1i0", `1`))
		mustPut(t, c, key(sessA, 2, 0), rec("s2i0", `2`))
		mustPut(t, c, key(sessA, 1, 1), rec("s1i1", `3`))
		for k, name := range map[sandbox.CallKey]string{
			key(sessA, 1, 0): "s1i0", key(sessA, 2, 0): "s2i0", key(sessA, 1, 1): "s1i1",
		} {
			got, ok, err := c.Get(ctx, k)
			if err != nil || !ok || got.Name != name {
				t.Errorf("Get(%+v) = %+v, %v, %v; want %s", k, got, ok, err, name)
			}
		}
		if has(t, c, key(sessA, 2, 1)) {
			t.Error("a key never stored was a hit")
		}
	})

	t.Run("sessions are isolated", func(t *testing.T) {
		c := h.NewCache()
		mustPut(t, c, key(sessA, 1, 0), rec("a", `1`))
		if has(t, c, key(sessB, 1, 0)) {
			t.Error("another session saw the record")
		}
		mustPut(t, c, key(sessB, 1, 0), rec("b", `2`))
		if got, _, _ := c.Get(ctx, key(sessA, 1, 0)); got.Name != "a" {
			t.Errorf("session A's record became %+v", got)
		}
	})

	t.Run("Forget drops one run and nothing else", func(t *testing.T) {
		c := h.NewCache()
		mustPut(t, c, key(sessA, 1, 0), rec("x", `1`))
		mustPut(t, c, key(sessA, 1, 1), rec("y", `2`))
		mustPut(t, c, key(sessA, 2, 0), rec("other-seq", `3`))
		mustPut(t, c, key(sessB, 1, 0), rec("other-session", `4`))
		if err := c.Forget(ctx, sessA, 1); err != nil {
			t.Fatalf("Forget: %v", err)
		}
		for _, k := range []sandbox.CallKey{key(sessA, 1, 0), key(sessA, 1, 1)} {
			if has(t, c, k) {
				t.Errorf("%+v survived Forget", k)
			}
		}
		for _, k := range []sandbox.CallKey{key(sessA, 2, 0), key(sessB, 1, 0)} {
			if !has(t, c, k) {
				t.Errorf("%+v was dropped by a Forget of another run", k)
			}
		}
	})

	t.Run("Forget of an unknown run is harmless", func(t *testing.T) {
		c := h.NewCache()
		if err := c.Forget(ctx, sessA, 9); err != nil {
			t.Fatalf("Forget on an empty cache: %v", err)
		}
	})

	t.Run("a forgotten key can be stored again", func(t *testing.T) {
		c := h.NewCache()
		mustPut(t, c, key(sessA, 1, 0), rec("old", `1`))
		if err := c.Forget(ctx, sessA, 1); err != nil {
			t.Fatal(err)
		}
		mustPut(t, c, key(sessA, 1, 0), rec("new", `2`))
		if got, ok, _ := c.Get(ctx, key(sessA, 1, 0)); !ok || got.Name != "new" {
			t.Errorf("got %+v, %v", got, ok)
		}
	})
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
