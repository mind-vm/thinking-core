-- The run an event belongs to, stamped when it is written. A diagram shows one
-- run of an instance (a continueAsNew starts the next), and which events are
-- the current run's cannot be read off the feed by position: the first phase
-- of a run writes effect_queued and agent_started before the steps that carry
-- the run_id in their payload, so "everything after the first step" loses them.
--
-- Nullable: events written before this column have no run, and a reader falls
-- back to the payload's run_id for an instance that has none stamped.
ALTER TABLE events ADD COLUMN run_id text;
CREATE INDEX events_agent_run ON events (agent_id, run_id, id);
