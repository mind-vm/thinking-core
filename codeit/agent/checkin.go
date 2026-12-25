package agent

import (
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/mind-vm/thinking-core/sandbox"
)

// checkInEvery is how many scripts in a row may only look before the agent
// is asked where it stands. Solved runs read for 7 to 40 scripts before their
// first edit, so this is a question and not an order.
const checkInEvery = 15

// lookStreak counts the scripts since the agent last changed or ran something.
// Asked in the middle of such a streak, a model knew the bug and the fix and
// said it had no counter and kept going on momentum; one run read 120 scripts
// long and changed nothing (docs/bench/07-check-in.md).
type lookStreak struct {
	scripts atomic.Int32
	acted   atomic.Bool
}

func (s *lookStreak) act() { s.acted.Store(true) }

func (s *lookStreak) reset() { s.scripts.Store(0); s.acted.Store(false) }

// next counts one finished script and returns what to ask, mostly nothing.
func (s *lookStreak) next() string {
	if s.acted.Swap(false) {
		s.scripts.Store(0)
		return ""
	}
	n := s.scripts.Add(1)
	if n%checkInEvery != 0 {
		return ""
	}
	return fmt.Sprintf("Your last %d scripts only read or searched. Before the next one: what do you know about the cause, which fact is still missing, and is it enough to make the change? "+
		"If it is, make it now. If not, get that one fact, or run something that shows it. If the task needs no change, answer.", n)
}

// idleNotes notices a script that only took a note. glm-5.3-flash, told to start
// each script with one, wrote 14 in a row that said it was done, and never called
// answer(): half of that run's tokens (docs/bench/08-notes.md). All it had read
// in between was that the script printed nothing.
type idleNotes struct{ noted, called atomic.Bool }

// watch looks at every call, because a script that did something else is at work
// even when it prints nothing.
func (n *idleNotes) watch(p sandbox.Pack) sandbox.Pack {
	p.Funcs = slices.Clone(p.Funcs)
	for i := range p.Funcs {
		seen, run := &n.called, p.Funcs[i].Handler
		if p.Funcs[i].Name == "note" {
			seen = &n.noted
		}
		if run == nil {
			continue
		}
		p.Funcs[i].Handler = func(c sandbox.Call) (any, error) {
			seen.Store(true)
			return run(c)
		}
	}
	return p
}

func (n *idleNotes) reset() { n.noted.Store(false); n.called.Store(false) }

// next is told what the finished script brought back. In Python there is
// no note(), but a script of nothing but a comment comes to the same.
func (n *idleNotes) next(result string, python bool) string {
	noted, called := n.noted.Swap(false), n.called.Swap(false)
	if called || strings.TrimSpace(result) != "" {
		return ""
	}
	if python {
		return "That script called nothing and printed nothing. If the task is done, call answer(result) in the next script. " +
			"If not, put the work into the next script."
	}
	if !noted {
		return ""
	}
	return "Your note is kept, but that script did nothing else. If the task is done, call answer(result) in the next script. " +
		"If not, put the note and the work it announces into one script."
}

// watchExec makes a command count as acting.
func (s *lookStreak) watchExec(p sandbox.Pack) sandbox.Pack {
	for i := range p.Funcs {
		if p.Funcs[i].Name != "exec" {
			continue
		}
		run := p.Funcs[i].Handler
		p.Funcs[i].Handler = func(c sandbox.Call) (any, error) {
			s.act()
			return run(c)
		}
	}
	return p
}
