package workflow

// moves is the state diagram of the fachkonzept (section 5) plus three moves
// the diagram leaves out and the engine needs:
//
//   - completed -> running: a message to a finished agent starts another run;
//     an agent is a long-lived identity, not a single task.
//   - waiting -> paused, sleeping -> paused: pausing an agent must not require
//     waiting for its approval or timer first.
//
// Anything not listed is a bug in the caller, and the commit refuses it.
var moves = map[Status][]Status{
	StatusCreated:   {StatusRunning, StatusKilled},
	StatusRunning:   {StatusRunning, StatusWaiting, StatusSleeping, StatusPaused, StatusCompleted, StatusFailed, StatusKilled},
	StatusWaiting:   {StatusRunning, StatusPaused, StatusKilled},
	StatusSleeping:  {StatusRunning, StatusPaused, StatusKilled},
	StatusPaused:    {StatusRunning, StatusKilled},
	StatusCompleted: {StatusRunning},
	StatusFailed:    {},
	StatusKilled:    {},
}

// allowed reports whether an agent may move from one status to another.
func allowed(from, to Status) bool {
	for _, s := range moves[from] {
		if s == to {
			return true
		}
	}
	return false
}
