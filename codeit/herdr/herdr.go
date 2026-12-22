// Package herdr tells the terminal workspace manager herdr what the agent in
// its pane is doing, so that herdr lists codeit like the agents it knows.
//
// It speaks the socket API as `herdr api schema` describes it: one JSON
// request per line and connection.
package herdr

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

// State is what the agent is doing.
type State string

const (
	Idle    State = "idle"
	Working State = "working"
	// Blocked waits for a person.
	Blocked State = "blocked"
)

const (
	agentName = "codeit"
	source    = "codeit"
	// timeout bounds one request. herdr is on the same machine, and a
	// report nobody takes is worth no waiting.
	timeout = time.Second
)

// Reporter sends reports in the background. A nil Reporter does nothing,
// which is what New returns outside herdr.
type Reporter struct {
	socket, pane string

	mu      sync.Mutex
	seq     uint64
	want    *params // the newest report not yet sent
	last    params
	wake    chan struct{}
	done    chan struct{}
	closed  bool
	session string
}

type params struct {
	Pane      string   `json:"pane_id"`
	Source    string   `json:"source"`
	Agent     string   `json:"agent"`
	State     State    `json:"state,omitempty"`
	Message   string   `json:"message,omitempty"`
	SessionID string   `json:"agent_session_id,omitempty"`
	Resume    []string `json:"resume_argv,omitempty"`
	Seq       uint64   `json:"seq"`
}

// New reports for the pane this process runs in.
func New(getenv func(string) string) *Reporter {
	socket, pane := getenv("HERDR_SOCKET_PATH"), getenv("HERDR_PANE_ID")
	if getenv("HERDR_ENV") != "1" || socket == "" || pane == "" {
		return nil
	}
	r := &Reporter{
		socket: socket, pane: pane,
		// herdr ignores a report whose number is not above the last one it
		// saw in the pane, and the pane outlives this process.
		seq:  uint64(time.Now().UnixNano()),
		wake: make(chan struct{}, 1), done: make(chan struct{}),
	}
	go r.loop()
	return r
}

// Session names the session on the screen, which herdr can resume after it
// was restarted itself.
func (r *Reporter) Session(id string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.session = id
	r.mu.Unlock()
	r.Report(Idle, "")
}

// Report says what the agent does now; message is what it waits for. It
// returns at once. Reports that come faster than they can be sent are
// skipped, all but the newest.
func (r *Reporter) Report(s State, message string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	p := params{Pane: r.pane, Source: source, Agent: agentName, State: s, Message: message, SessionID: r.session}
	if r.session != "" {
		p.Resume = []string{agentName, "--session", r.session}
	}
	if p.State == r.last.State && p.Message == r.last.Message && p.SessionID == r.last.SessionID {
		return
	}
	r.last = p
	r.seq++
	p.Seq = r.seq
	r.want = &p
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Close gives the pane back: herdr goes on to judge it by what it shows.
func (r *Reporter) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	r.want = nil
	r.seq++
	release := params{Pane: r.pane, Source: source, Agent: agentName, Seq: r.seq}
	r.mu.Unlock()
	close(r.wake)
	<-r.done // so the release is the last thing herdr hears
	_ = call(r.socket, "pane.release_agent", release)
}

func (r *Reporter) loop() {
	defer close(r.done)
	for range r.wake {
		r.mu.Lock()
		p := r.want
		r.want = nil
		r.mu.Unlock()
		if p != nil {
			// herdr may be gone or older; the session goes on without it.
			_ = call(r.socket, "pane.report_agent", *p)
		}
	}
}

func call(socket, method string, p params) error {
	conn, err := net.DialTimeout("unix", socket, timeout)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	b, err := json.Marshal(map[string]any{"id": fmt.Sprintf("%s:%d", source, p.Seq), "method": method, "params": p})
	if err != nil {
		return err
	}
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return err
	}
	// Read the answer, or closing the connection could cut the request off.
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return err
	}
	var reply struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(line, &reply); err != nil {
		return err
	}
	if len(reply.Error) > 0 && string(reply.Error) != "null" {
		return errors.New("herdr: " + string(reply.Error))
	}
	return nil
}
