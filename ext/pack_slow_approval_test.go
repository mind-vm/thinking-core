package ext_test

import (
	"testing"
	"time"

	"github.com/mind-vm/thinking-core/ext"
	"github.com/mind-vm/thinking-core/sandbox"
)

type slowApprover struct{ delay time.Duration }

func (a slowApprover) Request(sandbox.InputRequestData) (any, error) {
	time.Sleep(a.delay)
	return true, nil
}

// The approval prompt is a person thinking, not the script running: a slow
// "yes" under a short exec timeout must still let the write happen.
func TestSlowApprovalDoesNotTripTheExecTimeout(t *testing.T) {
	sb, dir := workspaceAt(t, sampleTree, ext.WorkspaceOptions{Approver: slowApprover{delay: 300 * time.Millisecond}}, sandbox.DefaultPolicy{})
	sb.SetExecTimeout(100 * time.Millisecond)

	run(t, sb, `return writeFile("slow.txt", "x");`)
	assertFile(t, dir, "slow.txt", "x")
}
