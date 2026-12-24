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
	files []string // changed since the last command
	told  int      // how many of files Hint has named
}

// Wrote is WorkspaceOptions.BeforeWrite, or is called from it.
func (w *ChangeWatch) Wrote(_ context.Context, rel string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	// A file that changes again after Hint named it is news once more.
	if i := slices.Index(w.files, rel); i >= 0 {
		if i >= w.told {
			return
		}
		w.files = slices.Delete(w.files, i, i+1)
		w.told--
	}
	w.files = append(w.files, rel)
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
			w.Reset()
			return run(c)
		}
	}
	return p
}

// Hint is what to tell the model about the files no command has seen, empty
// when there are none. It names a change once, so an answer is held up once
// and the model may decide that nothing needs a check.
func (w *ChangeWatch) Hint() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	files := w.files[w.told:]
	w.told = len(w.files)
	if len(files) == 0 {
		return ""
	}
	return fmt.Sprintf("%s changed after the last command you ran, so nothing has checked the files as they are now. "+
		"If that can matter, run the check again and read its output; then answer.", strings.Join(files, ", "))
}

// Unchecked are the files that changed after the last command, whether or not
// Hint has named them: the model may let them be, and the person reading its
// answer should still know. It says that no command ran, not that one which ran
// was a check; only the reader can judge that, in any language.
func (w *ChangeWatch) Unchecked() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.files)
}

// Reset forgets every change. A host with one watch per session calls it when
// a message starts, so a message answers only for its own.
func (w *ChangeWatch) Reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.files, w.told = nil, 0
}
