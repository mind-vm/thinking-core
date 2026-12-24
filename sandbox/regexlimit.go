package sandbox

import (
	"math"
	"time"

	"github.com/dlclark/regexp2/v2"
)

// maxRegexTime is how long one match of a regular expression may take. An
// honest pattern on a large file needs milliseconds; one that backtracks, like
// /^(a+)+$/ on a few dozen letters, would run for years.
const maxRegexTime = 5 * time.Second

// While regexp2 searches, no Interrupt reaches the script: without a limit of
// its own such a pattern outlives the exec timeout and a cancelled run, and
// holds a CPU of the host for good. With one the script gets a RangeError, and
// the exec timeout holds again to within one match.
//
// regexp2's default is the only way to it until goja has a limit per runtime
// (dop251/goja#915). It is a variable of the whole process, so it is set once,
// before any sandbox compiles a pattern, and only when the host has not chosen
// a limit itself.
func init() {
	if regexp2.DefaultMatchTimeout == time.Duration(math.MaxInt64) {
		regexp2.DefaultMatchTimeout = maxRegexTime
	}
}
