package workflow

import (
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// QueueAgents is the River queue every agent_phase job runs in.
const QueueAgents = "agents"

// PhaseArgs is the job that advances one agent. It carries no epoch: the
// worker reads the agent when it starts, so a job inserted before a pause is
// harmless after it, and one skipped as a duplicate of a running job is
// covered by that job, which finds the new state when it commits (see
// commitPhase).
type PhaseArgs struct {
	AgentID string `json:"agent_id" river:"unique"`
}

func (PhaseArgs) Kind() string { return "agent_phase" }

// InsertOpts makes the job unique per agent while one is waiting to run, is
// running or is waiting to be retried. Completed is left out on purpose: the
// job that finishes a phase inserts the next one in the same transaction, and
// that insert must not be refused because of the row it just completed.
func (PhaseArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       QueueAgents,
		MaxAttempts: maxAttempts,
		UniqueOpts: river.UniqueOpts{
			ByArgs: true,
			ByState: []rivertype.JobState{
				rivertype.JobStateAvailable,
				rivertype.JobStatePending,
				rivertype.JobStateRunning,
				rivertype.JobStateRetryable,
				rivertype.JobStateScheduled,
			},
		},
	}
}

// maxAttempts is River's attempt budget for a phase job; the last attempt is
// where a transient failure stops being retried and fails the agent.
const maxAttempts = 5

// phaseInsertOpts is PhaseArgs.InsertOpts with a start time. It is spelled
// out because options passed to InsertTx replace the args' own rather than
// merging with them.
func phaseInsertOpts(at time.Time) *river.InsertOpts {
	o := PhaseArgs{}.InsertOpts()
	o.ScheduledAt = at
	return &o
}
