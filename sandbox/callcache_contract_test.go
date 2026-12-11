package sandbox_test

import (
	"testing"

	"github.com/mind-vm/thinking-core/agentlooptest"
	"github.com/mind-vm/thinking-core/sandbox"
)

func TestMemoryCallCache_Contract(t *testing.T) {
	agentlooptest.CallCacheContract(t, agentlooptest.CallCacheHarness{
		NewCache: func() sandbox.CallCache { return sandbox.NewMemoryCallCache() },
	})
}
