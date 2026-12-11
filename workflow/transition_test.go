package workflow

import "testing"

// The table is the state diagram of the fachkonzept section 5, written out
// edge by edge, so that adding an edge to the code without the document (or
// the other way round) fails here.
func TestAllowed(t *testing.T) {
	all := []Status{StatusCreated, StatusRunning, StatusWaiting, StatusSleeping, StatusPaused, StatusCompleted, StatusFailed, StatusKilled}
	want := map[[2]Status]bool{
		// the diagram
		{StatusCreated, StatusRunning}:   true,
		{StatusRunning, StatusRunning}:   true,
		{StatusRunning, StatusWaiting}:   true,
		{StatusRunning, StatusSleeping}:  true,
		{StatusRunning, StatusPaused}:    true,
		{StatusWaiting, StatusRunning}:   true,
		{StatusSleeping, StatusRunning}:  true,
		{StatusPaused, StatusRunning}:    true,
		{StatusRunning, StatusCompleted}: true,
		{StatusRunning, StatusFailed}:    true,
		{StatusCreated, StatusKilled}:    true,
		{StatusRunning, StatusKilled}:    true,
		{StatusWaiting, StatusKilled}:    true,
		{StatusSleeping, StatusKilled}:   true,
		{StatusPaused, StatusKilled}:     true,
		// what the engine adds, see moves
		{StatusCompleted, StatusRunning}: true,
		{StatusWaiting, StatusPaused}:    true,
		{StatusSleeping, StatusPaused}:   true,
		{StatusSleeping, StatusFailed}:   true,
		{StatusPaused, StatusWaiting}:    true,
		{StatusPaused, StatusSleeping}:   true,
	}
	for _, from := range all {
		for _, to := range all {
			if got := allowed(from, to); got != want[[2]Status{from, to}] {
				t.Errorf("allowed(%s, %s) = %v, want %v", from, to, got, want[[2]Status{from, to}])
			}
		}
	}
}

func TestAllowedTerminalStatesStay(t *testing.T) {
	for _, from := range []Status{StatusFailed, StatusKilled} {
		for _, to := range []Status{StatusRunning, StatusWaiting, StatusCompleted} {
			if allowed(from, to) {
				t.Errorf("%s must be final, but may move to %s", from, to)
			}
		}
	}
}
