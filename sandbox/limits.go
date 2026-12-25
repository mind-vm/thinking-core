package sandbox

import (
	"time"

	"github.com/mind-vm/goja"
)

// DefaultMemoryLimit is what the values of one sandbox may take. It leaves room
// for data an agent has any business holding in a script, and keeps one that
// builds without end from taking the process, and everybody else's run, along.
const DefaultMemoryLimit = 256 << 20

// maxRegexTime is how long one match of a regular expression may take. An
// honest pattern on a large file needs milliseconds; one that backtracks, like
// /^(a+)+$/ on a few dozen letters, would run for years, and no interrupt
// reaches the script meanwhile. With this the script gets a RangeError, and the
// exec timeout holds to within one match.
const maxRegexTime = 5 * time.Second

// limitRuntime sets what no host has to think of. The scripts are written by a
// model, or by people nobody vouches for, and share the process with others;
// goja as it comes has no limit on memory, and a deeply nested array ends the
// whole process. That is why this module uses the fork mind-vm/goja.
func limitRuntime(rt *goja.Runtime) {
	rt.SetMemoryLimit(DefaultMemoryLimit)
	rt.SetRegexpMatchTimeout(maxRegexTime)
}

// SetMemoryLimit overrides DefaultMemoryLimit, in bytes. Zero or less removes
// the limit. A script that goes over it ends with an error it cannot catch, and
// the state of the turn before is kept.
//
// The limit is on what the script holds. The process needs more, up to several
// times as much for a moment, for garbage and for Go's collector; a host that
// runs n sandboxes at once plans with that.
func (s *Sandbox) SetMemoryLimit(bytes int64) {
	s.runtime.SetMemoryLimit(bytes)
}
