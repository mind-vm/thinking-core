package agent

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/mind-vm/thinking-core/codeit/visible"
	"github.com/mind-vm/thinking-core/sandbox"
)

// What a message may cost is asked and not guessed. In 92 recorded runs the
// same failure came three times in only 5, so repetition does not tell a lost
// run from one that needs longer. Cost is at least what matters to the person:
// the 6 longest of those runs took a third of all tokens.

// ErrStopped ends a run whose person chose to stop at the question about its
// tokens, ErrMaxTokens one that reached Config.MaxTokens.
var (
	ErrStopped   = errors.New("stopped at the question about tokens")
	ErrMaxTokens = errors.New("out of tokens before the task was done")
)

const (
	goOn   = "go on"
	stopIt = "stop here"
)

// spending decides when one message has cost enough to ask about.
type spending struct {
	mu   sync.Mutex
	next int   // ask from here on; 0 never asks
	max  int   // refuse calls from here on; 0 never does
	halt error // set, no model call is made any more
}

// due says whether to ask now, and moves the next question to twice the
// tokens: a long task that is going well is asked about a few times and not at
// every step of the same size.
func (s *spending) due(used int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.next <= 0 || used < s.next {
		return false
	}
	for s.next <= used {
		s.next *= 2
	}
	return true
}

// stop takes effect at the next model call and not at once: a run cancelled
// between a script and its result would lose the result, and going on later
// would run the script a second time.
func (s *spending) stop(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.halt = err
}

// allow is asked before each model call with what the run has used.
func (s *spending) allow(used int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.halt == nil && s.max > 0 && used >= s.max {
		s.halt = ErrMaxTokens
	}
	return s.halt
}

func (s *spending) halted() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.halt
}

// askTokens stops between two scripts to ask whether the message may cost more.
// Only in front of a person: without one there is Config.MaxTokens.
func (a *Agent) askTokens(who *person, m *meter) {
	t := m.sum()
	if !a.cfg.Attended || !m.spend.due(t.In+t.Out) {
		return
	}
	v, err := who.Request(sandbox.InputRequestData{
		InputType: "choice",
		Message:   tokenQuestion(t, a.writing()),
		Options:   []string{goOn, stopIt},
	})
	// A cancelled run has its own end; every other answer than yes is a no.
	if err == nil && v != goOn {
		m.spend.stop(ErrStopped)
	}
}

func tokenQuestion(t Tokens, files []string) string {
	changed := "no file changed yet"
	if n := len(files); n > 0 {
		changed = "changed " + nameFiles(files)
	}
	return fmt.Sprintf("This message has used %s tokens so far (%s of them cached) in %d steps, %s. Go on?", millions(t.In+t.Out), millions(t.Cached), t.Calls, changed)
}

func millions(n int) string {
	if n < 1_000_000 {
		return fmt.Sprintf("%dk", n/1000)
	}
	return fmt.Sprintf("%.1fM", float64(n)/1e6)
}

// writing are the files the running message has written, sorted.
func (a *Agent) writing() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	if a.current != nil {
		for rel := range a.current.before {
			out = append(out, rel)
		}
	}
	slices.Sort(out)
	return out
}

// maxNamed bounds the files named in one line.
const maxNamed = 3

func nameFiles(files []string) string {
	more := ""
	if n := len(files) - maxNamed; n > 0 {
		files, more = files[:maxNamed], fmt.Sprintf(" and %d more", n)
	}
	return strings.ReplaceAll(visible.Text(strings.Join(files, ", ")), "\n", "␊") + more
}
