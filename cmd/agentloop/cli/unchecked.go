package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/sandbox"
)

// uncheckedChanges remembers which files changed after the last command ran.
//
// An answer given then is about a tree nobody has looked at. glm-5.3-flash
// ran the tests, saw them pass, and in the script that answered "tests pass"
// also left an empty Go file behind that broke the build. The answer goes
// back once, with the files named; what is worth checking is the model's to
// decide, since a changed README needs no test run.
type uncheckedChanges struct {
	mu    sync.Mutex
	files []string
}

func (u *uncheckedChanges) wrote(_ context.Context, rel string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !slices.Contains(u.files, rel) {
		u.files = append(u.files, rel)
	}
}

// take returns the files and forgets them, so nothing is asked about twice
// and nothing carries into a chat's next message.
func (u *uncheckedChanges) take() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	files := u.files
	u.files = nil
	return files
}

// answerCheck is agentloop.Config.AnswerCheck. The loop bounds it to one
// correction per run.
func (u *uncheckedChanges) answerCheck(context.Context, agentloop.AnswerCheckInput) (string, error) {
	files := u.take()
	if len(files) == 0 {
		return "", nil
	}
	return fmt.Sprintf("%s changed after the last command you ran, so nothing has checked the files as they are now. "+
		"If that can matter, run the check again and read its output; then answer.", strings.Join(files, ", ")), nil
}

// watchExec makes every exec() of the pack clear the list: whatever changed
// before a command, the command saw.
func (u *uncheckedChanges) watchExec(p sandbox.Pack) sandbox.Pack {
	for i := range p.Funcs {
		if p.Funcs[i].Name != "exec" {
			continue
		}
		run := p.Funcs[i].Handler
		p.Funcs[i].Handler = func(c sandbox.Call) (any, error) {
			u.take()
			return run(c)
		}
	}
	return p
}
