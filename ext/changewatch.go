package ext

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/mind-vm/thinking-core/sandbox"
)

// ChangeWatch remembers which files changed after the last command ran. The
// zero value is ready; one belongs to one session.
//
// An answer given then is about a tree nobody has looked at. glm-5.3-flash
// ran the tests, saw them pass, and in the script that answered "tests pass"
// also left an empty Go file behind that broke the build. A host returns Hint
// from agentloop.Config.AnswerCheck, so the answer goes back once with the
// files named; what is worth checking is the model's to decide, since a
// changed README needs no test run.
type ChangeWatch struct {
	mu    sync.Mutex
	files []string
}

// Wrote is WorkspaceOptions.BeforeWrite, or is called from it.
func (w *ChangeWatch) Wrote(_ context.Context, rel string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !slices.Contains(w.files, rel) {
		w.files = append(w.files, rel)
	}
}

// WatchExec makes every exec() of the pack clear the list: whatever changed
// before a command, the command saw.
func (w *ChangeWatch) WatchExec(p sandbox.Pack) sandbox.Pack {
	for i := range p.Funcs {
		if p.Funcs[i].Name != "exec" {
			continue
		}
		run := p.Funcs[i].Handler
		p.Funcs[i].Handler = func(c sandbox.Call) (any, error) {
			w.take()
			return run(c)
		}
	}
	return p
}

// Hint is what to tell the model about the files no command has seen, empty
// when there are none. It forgets them, so nothing is asked about twice and
// nothing carries into the session's next message.
func (w *ChangeWatch) Hint() string {
	files := w.take()
	if len(files) == 0 {
		return ""
	}
	return fmt.Sprintf("%s changed after the last command you ran, so nothing has checked the files as they are now. "+
		"If that can matter, run the check again and read its output; then answer.", strings.Join(files, ", "))
}

func (w *ChangeWatch) take() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	files := w.files
	w.files = nil
	return files
}
