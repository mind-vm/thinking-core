package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	backtracks = `/^(?=(a+)+$)(a+)+$/`
	manyWays   = `const s = "a".repeat(40) + "b"; `
)

func quickRegexes() *Sandbox {
	sb := New()
	sb.runtime.SetRegexpMatchTimeout(200 * time.Millisecond)
	return sb
}

// Every way to use a pattern has to fail loudly: "no match" would be an answer
// the script believes.
func TestABacktrackingRegexIsAnError(t *testing.T) {
	for _, js := range []string{
		`log(` + backtracks + `.test(s))`, `log(` + backtracks + `.exec(s))`, `log(s.match(` + backtracks + `))`,
		`log(s.replace(` + backtracks + `, ""))`, `log(s.search(` + backtracks + `))`, `log(s.split(` + backtracks + `))`,
		`log([...s.matchAll(` + backtracks + `g)].length)`, `log(new RegExp("^(a+)+$").test(s))`,
	} {
		start := time.Now()
		_, _, err := quickRegexes().ExecuteTurn(manyWays+js, nil)
		if err == nil || !strings.Contains(err.Error(), "RangeError") || !strings.Contains(err.Error(), "match timeout") {
			t.Errorf("%s: err = %v", js, err)
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("%s took %s", js, d)
		}
	}
}

// Catching the error and trying again must not escape the other limits.
func TestARegexLoopObeysTimeoutAndCancel(t *testing.T) {
	loop := manyWays + `while (true) { try { ` + backtracks + `.test(s) } catch (e) {} }`
	sb := quickRegexes()
	sb.SetExecTimeout(500 * time.Millisecond)
	if _, _, err := sb.ExecuteTurn(loop, nil); err == nil || !strings.Contains(err.Error(), "execution timeout exceeded") {
		t.Errorf("err = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, _, err := quickRegexes().ExecuteTurnContext(ctx, loop, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("cancelled: err = %v", err)
	}
}

// Each of these took the process down, or all of its memory, or its time.
func TestAScriptCannotTakeTheProcess(t *testing.T) {
	for _, tc := range []struct{ js, says string }{
		{`const a = []; for (;;) a.push({ x: a.length })`, "memory limit of 8 MB exceeded"},
		{`let s = "ab"; for (;;) s += s`, "memory limit of 8 MB exceeded"},
		{`state.x = "x".repeat(1e9)`, "memory limit of 8 MB exceeded"},
		{`try { const a = []; for (;;) a.push([]) } catch (e) { log("went on") }`, "memory limit of 8 MB exceeded"},
		{`let a = []; for (let i = 0; i < 5e3; i++) a = [a]; a.join()`, "nested too deep"},
		{`let a = []; for (let i = 0; i < 5e3; i++) a = [a]; state.a = a`, "nested too deep"},
		{`(function f() { return f() + 1; })()`, "memory limit of 8 MB exceeded"},
		{`Array(4294967295).indexOf(1)`, "execution timeout exceeded"},
	} {
		sb := New()
		sb.SetMemoryLimit(8 << 20)
		// Only the last case is about time. The others get plenty: under the
		// race detector they need several seconds to fill 8 MB.
		sb.SetExecTimeout(20 * time.Second)
		if strings.Contains(tc.says, "timeout") {
			sb.SetExecTimeout(time.Second)
		}
		start := time.Now()
		logs, ret, err := sb.ExecuteTurn(tc.js, json.RawMessage(`{"kept":1}`))
		if err == nil || !strings.Contains(err.Error(), tc.says) || logs != "" || ret != nil {
			t.Errorf("%s\n = %q, %.80s, %v; want an error with %q", tc.js, logs, ret, err, tc.says)
		}
		if d := time.Since(start); d > 15*time.Second {
			t.Errorf("%s took %s", tc.js, d)
		}
		// The sandbox is good for the next turn.
		if logs, _, err := sb.ExecuteTurn(`log(state.kept + 1)`, json.RawMessage(`{"kept":1}`)); err != nil || strings.TrimSpace(logs) != "2" {
			t.Errorf("after %s: %q, %v", tc.js, logs, err)
		}
	}
}

func TestOneScriptDoesNotEndAnother(t *testing.T) {
	var wg sync.WaitGroup
	stop := time.Now().Add(time.Second)
	wg.Go(func() {
		for time.Now().Before(stop) {
			sb := New()
			sb.SetMemoryLimit(32 << 20)
			if _, _, err := sb.ExecuteTurn(`const a = []; for (;;) a.push("x".repeat(100) + a.length)`, nil); err == nil {
				t.Error("a script without end came to one")
			}
		}
	})
	for range 4 {
		wg.Go(func() {
			for time.Now().Before(stop) {
				sb := New()
				sb.SetMemoryLimit(4 << 20)
				if logs, _, err := sb.ExecuteTurn(`log(Array.from({ length: 5000 }, (_, i) => ({ i })).filter(x => x.i % 2).length)`, nil); err != nil || strings.TrimSpace(logs) != "2500" {
					t.Errorf("beside it: %q, %v", logs, err)
				}
			}
		})
	}
	wg.Wait()
}
