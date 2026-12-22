package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

type countedHandlers struct{ n map[string]int }

func replaySandbox(t *testing.T, cache CallCache, seq int64) (*Sandbox, *countedHandlers) {
	t.Helper()
	h := &countedHandlers{n: map[string]int{}}
	s := New(SleepPack())
	s.SetSession(Session{ID: "sess", Seq: seq})
	s.SetReplayCache(cache)
	for name, class := range map[string]Class{"f": Read, "g": Compute, "w": Write, "x": Irreversible, "v": Write} {
		name := name
		s.Func(FuncSpec{Name: name, Class: class, Sensitive: name == "v", Handler: func(c Call) (any, error) {
			h.n[name]++
			if len(c.Args) > 0 && c.Args[0] == "boom" {
				return nil, errors.New("handler failed")
			}
			return map[string]any{"n": h.n[name], "name": name}, nil
		}})
	}
	return s, h
}

func TestReplayRunsEachCallOnceAcrossReRuns(t *testing.T) {
	cache := NewMemoryCallCache()
	s, h := replaySandbox(t, cache, 1)
	script := `f(); g(); w(); x(); sleep(5000)`
	for i := 0; i < 2; i++ {
		_, _, err := exec(s, script)
		if !errors.As(err, new(*Suspension)) {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	for name, n := range h.n {
		if n != 1 {
			t.Errorf("handler %s ran %d times over two runs, want 1", name, n)
		}
	}
}

func TestReplayReturnsTheRecordedResultAndEmitsCached(t *testing.T) {
	cache := NewMemoryCallCache()
	s, _ := replaySandbox(t, cache, 1)
	var events []Event
	s.SetOnEvent(func(e Event) { events = append(events, e) })
	script := `log(JSON.stringify(f())); sleep(5000)`
	exec(s, script)
	events = nil
	exec(s, script) // suspends again; only its call events matter
	var cached bool
	for _, e := range events {
		if e.Kind == EventCall && e.Payload["name"] == "f" {
			cached, _ = e.Payload["cached"].(bool)
		}
	}
	if !cached {
		t.Error("the replayed call's event did not say cached")
	}
	// Result values survive the round trip as JSON.
	s.SetResolutions(map[int]Resolution{1: {Kind: "woke"}})
	logs, _, err := exec(s, script)
	// Compared as JSON: goja walks a Go map in no fixed order, so the text
	// of the keys differs between runs (and did before the cache too).
	var got map[string]any
	if jerr := json.Unmarshal([]byte(logs), &got); err != nil || jerr != nil || got["n"] != float64(1) || got["name"] != "f" {
		t.Errorf("logs %q err %v %v", logs, err, jerr)
	}
}

func TestReplayReplaysAHandlerError(t *testing.T) {
	cache := NewMemoryCallCache()
	s, h := replaySandbox(t, cache, 1)
	script := `try { f("boom") } catch (e) { log(e.message) }; sleep(5000)`
	exec(s, script)
	s.SetResolutions(map[int]Resolution{1: {Kind: "woke"}})
	logs, _, err := exec(s, script)
	if err != nil || logs != "handler failed" || h.n["f"] != 1 {
		t.Errorf("logs %q err %v ran %d", logs, err, h.n["f"])
	}
}

func TestReplayDivergentIrreversibleCallErrors(t *testing.T) {
	cache := NewMemoryCallCache()
	s, h := replaySandbox(t, cache, 1)
	if _, _, err := exec(s, `x(); sleep(5000)`); !errors.As(err, new(*Suspension)) {
		t.Fatal(err)
	}
	// The re-run takes another path: call 0 is now w, a Write.
	logs, _, err := exec(s, `try { w() } catch (e) { log(e.message) }`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"script took a different path on re-run", "call #0 was x, now w", "stopped so x does not run twice"} {
		if !strings.Contains(logs, want) {
			t.Errorf("message %q lacks %q", logs, want)
		}
	}
	if h.n["w"] != 0 {
		t.Error("the divergent write ran")
	}
}

func TestReplayWriteWithOtherArgumentsErrors(t *testing.T) {
	cache := NewMemoryCallCache()
	s, h := replaySandbox(t, cache, 1)
	exec(s, `w("a"); sleep(5000)`)
	logs, _, err := exec(s, `try { w("b") } catch (e) { log(e.message) }`)
	if err != nil || !strings.Contains(logs, "call #0 was w with other arguments, now w") || h.n["w"] != 1 {
		t.Errorf("logs %q err %v ran %d", logs, err, h.n["w"])
	}
}

func TestReplayDivergentReadIsJustAMiss(t *testing.T) {
	cache := NewMemoryCallCache()
	s, _ := replaySandbox(t, cache, 1)
	exec(s, `f("a"); sleep(5000)`)
	logs, _, err := exec(s, `log(JSON.stringify(f("b")))`)
	var got map[string]any // goja walks a Go map in no fixed order
	if jerr := json.Unmarshal([]byte(logs), &got); err != nil || jerr != nil || got["n"] != float64(2) {
		t.Errorf("logs %q err %v %v", logs, err, jerr)
	}
}

type brokenCache struct {
	CallCache
	getErr, putErr error
}

func (b brokenCache) Get(ctx context.Context, k CallKey) (CallRecord, bool, error) {
	if b.getErr != nil {
		return CallRecord{}, false, b.getErr
	}
	return b.CallCache.Get(ctx, k)
}
func (b brokenCache) Put(ctx context.Context, k CallKey, r CallRecord) error {
	if b.putErr != nil {
		return b.putErr
	}
	return b.CallCache.Put(ctx, k, r)
}

func TestReplayIrreversiblePutFailureIsFatal(t *testing.T) {
	cache := brokenCache{CallCache: NewMemoryCallCache(), putErr: errors.New("db down")}
	s, h := replaySandbox(t, cache, 1)
	_, ret, err := exec(s, `try { x(); state.after = 1 } catch (e) { state.caught = 1 } finally { state.f = 1 }`)
	if err == nil || ret != nil || !strings.Contains(err.Error(), "x ran, but its result could not be recorded") {
		t.Fatalf("err %v ret %s", err, ret)
	}
	if h.n["x"] != 1 {
		t.Errorf("x ran %d times", h.n["x"])
	}
}

func TestReplayGetFailureFailsClosedOnlyForWrites(t *testing.T) {
	cache := brokenCache{CallCache: NewMemoryCallCache(), getErr: errors.New("db down")}
	s, h := replaySandbox(t, cache, 1)
	logs, _, err := exec(s, `try { w() } catch (e) { log(e.message) }`)
	if err != nil || !strings.Contains(logs, "db down") || h.n["w"] != 0 {
		t.Errorf("write: logs %q err %v ran %d", logs, err, h.n["w"])
	}
	if logs, _, err := exec(s, `log(JSON.stringify(f()))`); err != nil || h.n["f"] != 1 || logs == "" {
		t.Errorf("read: logs %q err %v ran %d", logs, err, h.n["f"])
	}
}

// A Sensitive call's result may be a secret, so it is never stored. But a
// Sensitive Write ran, and the re-run of its script must not do it again: only
// a marker survives, with no arguments and no result.
func TestReplaySensitiveWriteLeavesOnlyADoneMarker(t *testing.T) {
	cache := NewMemoryCallCache()
	s, h := replaySandbox(t, cache, 1)
	exec(s, `v("secret-arg")`)
	rec, ok, _ := cache.Get(context.Background(), CallKey{Session: "sess", Seq: 1, Index: 0})
	if !ok {
		t.Fatal("a Sensitive Write left no marker, so a re-run would do it twice")
	}
	if string(rec.Result) != "null" || rec.ArgsHash != "" || rec.Name != "v" {
		t.Errorf("marker = %+v, want Name v, null result, no args", rec)
	}
	if _, _, err := exec(s, `v("secret-arg"); sleep(5000)`); !errors.As(err, new(*Suspension)) {
		t.Fatal(err)
	}
	if h.n["v"] != 1 {
		t.Errorf("v ran %d times over two runs, want 1", h.n["v"])
	}
}

func TestReplaySensitiveReadAndComputeStayUncached(t *testing.T) {
	cache := NewMemoryCallCache()
	s, h := replaySandbox(t, cache, 1)
	for _, c := range []Class{Read, Compute} {
		name := "sens" + c.String()
		s.Func(FuncSpec{Name: name, Class: c, Sensitive: true, Handler: func(Call) (any, error) {
			h.n[name]++
			return "secret", nil
		}})
		exec(s, name+"(); "+name+"()")
		if h.n[name] != 2 {
			t.Errorf("%s ran %d times, want 2", name, h.n[name])
		}
	}
	for i := 0; i < 4; i++ {
		if _, ok, _ := cache.Get(context.Background(), CallKey{Session: "sess", Seq: 1, Index: i}); ok {
			t.Errorf("record at index %d for a Sensitive Read/Compute", i)
		}
	}
}

func TestReplaySensitiveWriteDivergenceStopsAndFailureStaysAFailure(t *testing.T) {
	cache := NewMemoryCallCache()
	s, _ := replaySandbox(t, cache, 1)
	exec(s, `try { v("boom") } catch (e) {}`)
	logs, _, _ := exec(s, `try { v("boom") } catch (e) { log(e.message) }`)
	if !strings.Contains(logs, "failed") {
		t.Errorf("replayed sensitive failure = %q, want it to still be a failure", logs)
	}
	logs, _, _ = exec(s, `try { w() } catch (e) { log(e.message) }`)
	if !strings.Contains(logs, "different path") {
		t.Errorf("divergent call over a sensitive marker = %q", logs)
	}
}

func TestReplaySeqZeroMeansNoCaching(t *testing.T) {
	cache := NewMemoryCallCache()
	s, h := replaySandbox(t, cache, 0)
	exec(s, `f(); sleep(5000)`)
	exec(s, `f(); sleep(5000)`)
	if h.n["f"] != 2 {
		t.Errorf("f ran %d times, want 2 (no identity, no cache)", h.n["f"])
	}
}

func TestReplayForgetDropsARun(t *testing.T) {
	cache := NewMemoryCallCache()
	s, h := replaySandbox(t, cache, 3)
	exec(s, `f(); sleep(5000)`)
	if err := cache.Forget(context.Background(), "sess", 3); err != nil {
		t.Fatal(err)
	}
	exec(s, `f(); sleep(5000)`)
	if h.n["f"] != 2 {
		t.Errorf("f ran %d times after Forget, want 2", h.n["f"])
	}
}

// Answers is what a host asks to know whether a script makes the calls a
// record holds, so it has to say what the replay says: same function, same
// arguments, and for a Sensitive Write (which stores no arguments) the name.
func TestCallRecordAnswers(t *testing.T) {
	rec := CallRecord{Name: "f", ArgsHash: hashArgs([]any{"a", 1.0})}
	if !rec.Answers(Call{Name: "f", Args: []any{"a", 1.0}}) {
		t.Error("the same call is not answered by its own record")
	}
	for name, c := range map[string]Call{
		"other name":      {Name: "g", Args: []any{"a", 1.0}},
		"other arguments": {Name: "f", Args: []any{"b", 1.0}},
		"fewer arguments": {Name: "f", Args: []any{"a"}},
	} {
		if rec.Answers(c) {
			t.Errorf("%s is answered by the record", name)
		}
	}
	marker := CallRecord{Name: "v", Result: json.RawMessage("null")}
	if !marker.Answers(Call{Name: "v", Class: Write, Sensitive: true, Args: []any{"whatever"}}) {
		t.Error("a Sensitive Write's marker records no arguments, so only its name can differ")
	}
}

// A call validates against the world before it runs, and running it changes
// that world: an edit's text is gone once the edit is made. When a later
// suspension re-runs the script, the call is answered from the cache, and
// Validate must be able to tell, or it refuses the replay of an edit that
// succeeded and the script never reaches the call it stopped at. The CLI met
// this as two editFile calls in one script. Validate still runs on the
// replay: a migration check relies on it reading what is true now.
func TestValidateSeesAReplayedCall(t *testing.T) {
	cache := NewMemoryCallCache()
	s := New(SleepPack())
	s.SetSession(Session{ID: "sess", Seq: 1})
	s.SetReplayCache(cache)
	var seen []bool
	edited, runs := false, 0
	s.Func(FuncSpec{
		Name: "edit", Class: Write,
		Validate: func(c Call) error {
			seen = append(seen, c.Replayed())
			if edited && !c.Replayed() {
				return errors.New("edit: the file does not contain that text")
			}
			return nil
		},
		Handler: func(c Call) (any, error) {
			runs++
			edited = true
			return 1, nil
		},
	})
	for i := 0; i < 2; i++ {
		if _, _, err := exec(s, `edit("a"); sleep(5000)`); !errors.As(err, new(*Suspension)) {
			t.Fatalf("run %d: %v, want the script to reach sleep() again", i+1, err)
		}
	}
	if runs != 1 {
		t.Errorf("the edit ran %d times, want 1", runs)
	}
	if fmt.Sprint(seen) != "[false true]" {
		t.Errorf("Validate saw Replayed() = %v, want [false true]", seen)
	}
}
