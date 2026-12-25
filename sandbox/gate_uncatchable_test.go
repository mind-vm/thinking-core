package sandbox

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/mind-vm/goja"
)

// A handler that calls back into the script gets the script's own end as an
// error. Returned as it is or wrapped, it must stay an end: turned into a
// JavaScript error, a try/catch would carry on past the limit.
func TestLimitReturnedByAHandlerCannotBeCaught(t *testing.T) {
	for _, wrap := range []bool{false, true} {
		for name, end := range map[string]error{
			"stack":     &goja.StackOverflowError{},
			"interrupt": &goja.InterruptedError{},
		} {
			t.Run(fmt.Sprintf("%s wrapped=%v", name, wrap), func(t *testing.T) {
				err := end
				if wrap {
					err = fmt.Errorf("callback: %w", end)
				}
				sb := New()
				sb.Func(FuncSpec{Name: "f", Class: Compute, Handler: func(Call) (any, error) { return nil, err }})
				logs, _, got := sb.ExecuteTurn(`try { f() } catch (e) { log("caught " + e) }`, nil)
				if got == nil || strings.Contains(logs, "caught") {
					t.Fatalf("err %v, logs %q: the script carried on", got, logs)
				}
				if name == "stack" && !errors.As(got, new(*goja.StackOverflowError)) {
					t.Errorf("got %T %v", got, got)
				}
			})
		}
	}
}
