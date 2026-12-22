// Package trace keeps a durable record of what a session did, for looking
// into it later: every model call in full, and every event of the loop.
//
// A session has two files. <session>.calls.jsonl is a tape (llm/tape): the
// complete requests and raw replies, taken outside the reply adapter, and
// playable again without a provider. <session>.events.jsonl is the loop's
// events in order. The tape repeats the conversation on every call, which
// costs disk and keeps each line readable, and replayable, on its own.
package trace

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/llm/tape"
	"github.com/mind-vm/thinking-core/redact"
)

// Log writes one session's trace. A nil *Log records nothing.
type Log struct {
	// Calls and Events are the two files' paths.
	Calls, Events string

	session string
	now     func() time.Time

	mu            sync.Mutex
	red           *redact.Redactor
	secrets       map[string]string
	calls, events *os.File
	seq           int
	err           error
	recorders     []*tape.Recorder
}

// Open appends to the session's files under dir/<year-month>. A session that
// goes on in another month starts new files there.
func Open(dir, session string, now func() time.Time) (*Log, error) {
	if now == nil {
		now = time.Now
	}
	dir = filepath.Join(dir, now().Format("2006-01"))
	// The prompts hold the user's source, so nobody else may read them.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	l := &Log{
		Calls:   filepath.Join(dir, session+".calls.jsonl"),
		Events:  filepath.Join(dir, session+".events.jsonl"),
		session: session, now: now, secrets: map[string]string{},
	}
	var err error
	if l.calls, err = appendTo(l.Calls); err != nil {
		return nil, err
	}
	if l.events, err = appendTo(l.Events); err != nil {
		l.calls.Close()
		return nil, err
	}
	return l, nil
}

func appendTo(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
}

// Hide keeps a secret out of everything written from now on.
func (l *Log) Hide(name, value string) {
	if l == nil || value == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.secrets[name] = value
	l.red = redact.FromSecrets(l.secrets)
}

func (l *Log) redactor() *redact.Redactor {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.red
}

// Client records every call c answers.
func (l *Log) Client(c llm.Client) llm.Client {
	if l == nil {
		return c
	}
	r := tape.NewRecorder(c, l.calls, func(s string) string { return l.redactor().Apply(s) })
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recorders = append(l.recorders, r)
	return r
}

type line struct {
	Seq     int       `json:"seq"`
	Time    time.Time `json:"time"`
	Session string    `json:"session"`
	Run     string    `json:"run"`
	Kind    string    `json:"kind"`
	Data    any       `json:"data"`
}

// Write appends one entry. A failure does not stop the run, which is worth
// more than its trace; Close reports it.
func (l *Log) Write(run, kind string, data any) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seq++
	b, err := json.Marshal(line{Seq: l.seq, Time: l.now().UTC(), Session: l.session, Run: run, Kind: kind, Data: data})
	if err == nil {
		_, err = l.events.Write(append(l.red.ApplyBytes(b), '\n'))
	}
	if err != nil && l.err == nil {
		l.err = err
	}
}

// Sync puts what was written on disk; called when a run ends.
func (l *Log) Sync() {
	if l == nil {
		return
	}
	_ = l.calls.Sync()
	_ = l.events.Sync()
}

// Close ends the trace and says whether it is complete.
func (l *Log) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	errs := []error{l.err}
	for _, r := range l.recorders {
		errs = append(errs, r.Err())
	}
	errs = append(errs, l.calls.Close(), l.events.Close())
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("the trace is incomplete: %w", err)
	}
	return nil
}
