package agent

import (
	"fmt"
	"strings"
	"time"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/codeit/visible"
	"github.com/mind-vm/thinking-core/sandbox"
)

// Msg is what a run tells its host, in order, on the channel Run returns:
// Event, Usage, Approval, Question, and Done once at the end. The host reads
// until the channel closes; a run waits for a host that stops reading.
type Msg interface{ msg() }

// Event is one event of the loop: a script, a call, a result, the answer.
type Event struct{ agentloop.RunEvent }

// Usage is one finished model call.
type Usage struct {
	Model string `json:"model"`
	Tokens
	Latency time.Duration `json:"latency"`
}

// Tokens counts what calls cost. Cached is part of In, Reasoning of Out.
type Tokens struct {
	Calls     int `json:"calls"`
	In        int `json:"in"`
	Cached    int `json:"cached"`
	Out       int `json:"out"`
	Reasoning int `json:"reasoning"`
}

func (t *Tokens) add(o Tokens) {
	t.Calls += o.Calls
	t.In += o.In
	t.Cached += o.Cached
	t.Out += o.Out
	t.Reasoning += o.Reasoning
}

// Approval asks whether a call may run. The script waits until Reply is
// called; only the first reply counts.
type Approval struct {
	// Func, Targets and Args are the call.
	Func    string
	Class   sandbox.Class
	Targets []string
	Args    []any
	// Question is the pack's own wording, Reason why the mode asks.
	Question string
	Reason   string
	Preview  Preview
	Reply    func(Answer)
}

// Answer is a person's reply to an Approval. The zero value is a no.
type Answer struct {
	Allow bool
	// Always remembers a yes for this target in this session: the file, or
	// the exact command.
	Always bool
	// Reason goes to the model with a no.
	Reason string
}

// Question is an ask() of the script. Reply takes the value for its
// InputType; see sandbox.InputRequester.
type Question struct {
	sandbox.InputRequestData
	Reply func(any)
}

// Done ends a run.
type Done struct {
	Result agentloop.RunResult
	Err    error
	// Tokens is what this run cost.
	Tokens Tokens
	// Unchecked are the files that changed after the run's last command; see
	// ext.ChangeWatch.Unchecked.
	Unchecked []string
}

// maxUnchecked bounds the names in a note that has one line.
const maxUnchecked = 3

// UncheckedNote tells the person that nothing ran on the files as they are now,
// empty when something did. The model was told and may have had good reason
// (a changed README), so it is a remark and not a warning.
func (d Done) UncheckedNote() string {
	files, more := d.Unchecked, ""
	if len(files) == 0 {
		return ""
	}
	if n := len(files) - maxUnchecked; n > 0 {
		files, more = files[:maxUnchecked], fmt.Sprintf(" and %d more", n)
	}
	return "not checked: no command ran after the last change to " + strings.ReplaceAll(visible.Text(strings.Join(files, ", ")), "\n", "␊") + more
}

func (Event) msg()    {}
func (Usage) msg()    {}
func (Approval) msg() {}
func (Question) msg() {}
func (Done) msg()     {}
