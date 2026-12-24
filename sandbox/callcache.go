package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/mind-vm/goja"
)

// A suspended script runs again from the top, so everything it already did
// before the call that waited would happen twice. The CallCache is what stops
// that: each gated call's outcome is recorded under (session, step, index),
// and the re-run is answered from the record instead of touching the world.
// For a Write or Irreversible call this is not an optimisation but the
// guarantee — a mail must not be sent twice because the script then waited
// on an approval.

// CallKey identifies one call of one script run: the session, the log
// position of the step whose script made it (Session.Seq), and the call's
// position among that script's calls.
type CallKey struct {
	Session string
	Seq     int64
	Index   int
}

// CallRecord is what a call produced. ArgsHash and Name let a re-run notice
// that it is making a different call than the one recorded.
type CallRecord struct {
	Name     string
	ArgsHash string
	// Result is the call's result as JSON; JSON null for none. Values do not
	// survive the trip unchanged: integers come back as float64, a struct as
	// a map. Handlers return those shapes anyway (see AGENTS.md).
	Result json.RawMessage
	// Err is the handler's error message when the call failed, so the re-run
	// fails the same way.
	Err string
}

// CallCache stores call records. An implementation that persists them lets a
// suspended run survive a restart; the in-memory one only survives the
// process.
type CallCache interface {
	Get(ctx context.Context, k CallKey) (CallRecord, bool, error)
	Put(ctx context.Context, k CallKey, r CallRecord) error
	// Forget drops every record of one script run, once its outcome is
	// stored and nobody will replay it.
	Forget(ctx context.Context, session string, seq int64) error
}

type memoryCallCache struct {
	mu sync.Mutex
	m  map[CallKey]CallRecord
}

// NewMemoryCallCache is a CallCache that lives as long as the process.
func NewMemoryCallCache() CallCache { return &memoryCallCache{m: map[CallKey]CallRecord{}} }

func (c *memoryCallCache) Get(_ context.Context, k CallKey) (CallRecord, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.m[k]
	return r, ok, nil
}

func (c *memoryCallCache) Put(_ context.Context, k CallKey, r CallRecord) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[k] = r
	return nil
}

func (c *memoryCallCache) Forget(_ context.Context, session string, seq int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.m {
		if k.Session == session && k.Seq == seq {
			delete(c.m, k)
		}
	}
	return nil
}

// replayedError is a recorded handler failure coming back. The gate throws
// it as is: the original message already carried the function's prefix, and
// adding the observer's own would read "f: f: ...".
type replayedError struct{ msg string }

func (e *replayedError) Error() string { return e.msg }

// SetReplayCache makes the sandbox record every gated call in c and answer a
// re-run from it. It sits in front of GateConfig.Observer: a replayed call
// is answered before any other observer is asked.
func (s *Sandbox) SetReplayCache(c CallCache) {
	if c == nil {
		s.replay = nil
		return
	}
	s.replay = ReplayObserver(c)
}

// ReplayObserver records calls in c and replays them. Every class is cached
// when the call has an identity (Session.Seq > 0): Read and External so a
// re-run sees the same results, Compute because ai() is not deterministic and
// emit* must not show twice, Write and Irreversible because they must never
// run again. A Sensitive call's result is never stored, as it may be a secret;
// a Sensitive Write or Irreversible one leaves a bare marker that it ran, so
// a re-run answers it with null instead of doing it twice.
// ask and sleep are not served from here; their answers arrive as
// Resolutions.
//
// A failure to look up or store is survivable for a call that can run twice
// harmlessly and fatal for one that cannot: for Write and Irreversible the
// lookup fails closed and a failed store halts the script.
func ReplayObserver(c CallCache) CallObserver { return replayObserver{c} }

type replayObserver struct{ c CallCache }

// skips says the call is not recorded at all. A Sensitive call is skipped
// unless it must not repeat: its result is never stored, but the fact that it
// ran is (see marked).
func (r replayObserver) skips(c Call) bool {
	return c.Session.Seq <= 0 || (c.Sensitive && !mustNotRepeat(c.Class))
}

func mustNotRepeat(c Class) bool { return c == Write || c == Irreversible }

// marked is a Sensitive call that cannot be re-run: it leaves a "done"
// marker, no arguments and no result, because a secret in either would end up
// in the cache, while a missing marker would run the side effect twice.
func (c Call) marked() bool { return c.Sensitive && mustNotRepeat(c.Class) }

// sensitiveFailed stands in for the message of a failed Sensitive call: the
// original may quote the secret, so the re-run learns only that it failed.
const sensitiveFailed = "this call failed when the script ran before (details withheld: it is sensitive)"

func (c Call) cacheKey() CallKey {
	return CallKey{Session: c.Session.ID, Seq: c.Session.Seq, Index: c.Index}
}

func (r replayObserver) Before(ctx context.Context, c Call) (any, bool, error) {
	if r.skips(c) {
		return nil, false, nil
	}
	rec, ok, err := r.c.Get(ctx, c.cacheKey())
	if err != nil {
		if mustNotRepeat(c.Class) {
			return nil, false, fmt.Errorf("could not check whether this call already ran (%v); stopped so it does not run twice", err)
		}
		return nil, false, nil
	}
	if !ok {
		return nil, false, nil
	}
	if !rec.Answers(c) {
		if mustNotRepeat(c.Class) {
			was := rec.Name
			if rec.Name == c.Name {
				was += " with other arguments"
			}
			return nil, false, &replayedError{fmt.Sprintf("script took a different path on re-run (call #%d was %s, now %s); stopped so %s does not run twice",
				c.Index, was, c.Name, rec.Name)}
		}
		return nil, false, nil
	}
	if rec.Err != "" {
		return nil, true, &replayedError{rec.Err}
	}
	var v any
	if len(rec.Result) > 0 {
		if err := json.Unmarshal(rec.Result, &v); err != nil {
			if mustNotRepeat(c.Class) {
				return nil, false, fmt.Errorf("its recorded result is unreadable (%v); stopped so it does not run twice", err)
			}
			return nil, false, nil
		}
	}
	return v, true, nil
}

func (r replayObserver) After(ctx context.Context, c Call, result any, herr error) error {
	if r.skips(c) {
		return nil
	}
	if c.marked() {
		rec := CallRecord{Name: c.Name, Result: json.RawMessage("null")}
		if herr != nil {
			rec.Err = sensitiveFailed
		}
		return r.c.Put(ctx, c.cacheKey(), rec)
	}
	if v, ok := result.(goja.Value); ok {
		result = v.Export()
	}
	raw, err := json.Marshal(result)
	if err != nil {
		raw = []byte("null")
	}
	rec := CallRecord{Name: c.Name, ArgsHash: hashArgs(c.Args), Result: raw}
	if herr != nil {
		rec.Err = herr.Error()
	}
	return r.c.Put(ctx, c.cacheKey(), rec)
}

// Answers reports whether the record is the account of this very call: the
// same function with the same arguments, which is the only case a re-run
// serves it from the cache. A host that wants to know whether a script would
// make the calls a recorded run made (a migration's dry run) asks here, so
// its idea of "the same call" cannot drift from the replay's.
func (r CallRecord) Answers(c Call) bool {
	return r.Name == c.Name && (c.marked() || r.ArgsHash == hashArgs(c.Args))
}

// hashArgs is what "the same call" means to a re-run: the exact arguments.
// A function-valued argument has no JSON form and hashes as a marker, which
// can only make two different calls look alike, never two equal ones differ.
func hashArgs(args []any) string {
	h := sha256.New()
	for _, a := range args {
		b, err := json.Marshal(a)
		if err != nil {
			b = []byte(`"<fn>"`)
		}
		h.Write(b)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// chainObserver asks several observers in order: the first to answer a call
// wins, every one sees what ran.
type chainObserver []CallObserver

func (o chainObserver) Before(ctx context.Context, c Call) (any, bool, error) {
	for _, ob := range o {
		if res, hit, err := ob.Before(ctx, c); hit || err != nil {
			return res, hit, err
		}
	}
	return nil, false, nil
}

func (o chainObserver) After(ctx context.Context, c Call, result any, err error) error {
	var first error
	for _, ob := range o {
		if aerr := ob.After(ctx, c, result, err); aerr != nil && first == nil {
			first = aerr
		}
	}
	return first
}
