package sandbox

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dlclark/regexp2/v2"
)

const (
	backtracks = `/^(?=(a+)+$)(a+)+$/`
	manyWays   = `const s = "a".repeat(40) + "b"; `
)

func shortRegexLimit(t *testing.T) {
	old := regexp2.DefaultMatchTimeout
	if old != maxRegexTime {
		t.Fatalf("the limit is %s, want %s", old, maxRegexTime)
	}
	regexp2.DefaultMatchTimeout = 200 * time.Millisecond
	t.Cleanup(func() { regexp2.DefaultMatchTimeout = old })
}

// Every way to use a pattern has to fail loudly: "no match" would be an answer
// the script believes.
func TestABacktrackingRegexIsAnError(t *testing.T) {
	shortRegexLimit(t)
	for _, js := range []string{
		`log(` + backtracks + `.test(s))`, `log(` + backtracks + `.exec(s))`, `log(s.match(` + backtracks + `))`,
		`log(s.replace(` + backtracks + `, ""))`, `log(s.search(` + backtracks + `))`, `log(s.split(` + backtracks + `))`,
		`log([...s.matchAll(` + backtracks + `g)].length)`, `log(new RegExp("^(a+)+$").test(s))`,
	} {
		start := time.Now()
		_, _, err := New().ExecuteTurn(manyWays+js, nil)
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
	shortRegexLimit(t)
	loop := manyWays + `while (true) { try { ` + backtracks + `.test(s) } catch (e) {} }`
	sb := New()
	sb.SetExecTimeout(500 * time.Millisecond)
	if _, _, err := sb.ExecuteTurn(loop, nil); err == nil || !strings.Contains(err.Error(), "execution timeout exceeded") {
		t.Errorf("err = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, _, err := New().ExecuteTurnContext(ctx, loop, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("cancelled: err = %v", err)
	}
}
