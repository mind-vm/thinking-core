package workflow

import "time"

// EditBounds are the longest deadlines the engine accepts, for a caller that
// checks an edit before the script runs (the offline CLI has no engine to ask).
// They are read from the constants the pack enforces, so the two cannot drift.
func EditBounds() (approveTTL, wait time.Duration) {
	return maxApproveTTL, maxWaitTimeout
}
