package sandbox_test

import (
	"testing"

	"github.com/mind-vm/thinking-core/agentlooptest"
	"github.com/mind-vm/thinking-core/sandbox"
)

func TestMemoryGrants_Contract(t *testing.T) {
	agentlooptest.GrantStoreContract(t, agentlooptest.GrantStoreHarness{
		NewStore: func() sandbox.GrantStore { return sandbox.NewMemoryGrants() },
	})
}
