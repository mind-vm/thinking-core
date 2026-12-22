package cli

import (
	"os"
	"slices"

	"github.com/mind-vm/thinking-core/agentloop"
	"github.com/mind-vm/thinking-core/ext"
	"github.com/mind-vm/thinking-core/llm"
	"github.com/mind-vm/thinking-core/sandbox"
)

// networkCapabilities are the capabilities --no-network removes.
var networkCapabilities = []string{"fetch", "http"}

// buildCapabilities assembles what the agent can do this run.
//
// It starts from agentloop.DefaultCapabilities and edits that slice in
// place rather than reconstructing it, so a capability added to the
// library later still reaches the CLI without a change here.
//
// Two edits. The workspace pack is appended, rooted at the directory
// the invocation names. And because there is a human, the agent may
// put a question to them: ask() is appended with asker, which is the
// prompter's question-asking face rather than its permission-granting
// one — see terminalPrompter.questions for why those differ. Who is
// asked to approve a call is not a capability's business: the sandbox's
// gate holds the prompter (see gateFor).
func buildCapabilities(o *options, client llm.Client, asker sandbox.InputRequester, root *os.Root, unchecked *uncheckedChanges, warn func(string)) []agentloop.Capability {
	caps := agentloop.DefaultCapabilities(client, o.model)

	caps = append(caps, agentloop.Capability{
		Name:        "ask",
		Description: "ask the user a question and wait for the answer",
		Build: func(agentloop.BuildContext) ([]sandbox.Pack, error) {
			return []sandbox.Pack{sandbox.InputPack(asker)}, nil
		},
	})

	if o.noNetwork {
		caps = slices.DeleteFunc(caps, func(c agentloop.Capability) bool {
			return slices.Contains(networkCapabilities, c.Name)
		})
	}

	if root != nil {
		caps = append(caps, agentloop.Capability{
			Name:        "workspace",
			Description: "read and change files in the project directory",
			Build: func(bc agentloop.BuildContext) ([]sandbox.Pack, error) {
				return []sandbox.Pack{
					ext.WorkspacePack(bc.Ctx, root, ext.WorkspaceOptions{
						// Models write a file they never listed and lose what
						// was in it: 44 times in 299 recorded coding runs,
						// existing tests among them.
						RequireReadBeforeWrite: true,
						BeforeWrite:            unchecked.wrote,
					}),
				}, nil
			},
		})
	}

	if !o.noExec {
		caps = append(caps, agentloop.Capability{
			Name:        "exec",
			Description: "run commands and read their output",
			Build: func(bc agentloop.BuildContext) ([]sandbox.Pack, error) {
				return []sandbox.Pack{
					unchecked.watchExec(ext.ExecPack(bc.Ctx, root, ext.ExecOptions{AllowShell: o.allowShell})),
				}, nil
			},
		})
	}
	return caps
}
