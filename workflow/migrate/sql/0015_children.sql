-- A child is an agent started by a workflow instance's agent() call. The
-- (parent, seq, index) triple names the call that started it: seq is the step
-- that holds the script, index the call within it. It is unique so that a
-- commit that is repeated cannot start a second child for one call, and it is
-- what the child's id is derived from.
--
-- ON DELETE CASCADE because a child means nothing without the instance that
-- waits for it; agents are not deleted in normal operation, only by an
-- operator removing a tenant.
ALTER TABLE agents
    ADD COLUMN parent_id    uuid REFERENCES agents ON DELETE CASCADE,
    ADD COLUMN parent_seq   bigint,
    ADD COLUMN parent_index int,
    -- The functions of the parent that return foreign text, as its sandbox
    -- marked them when it started this child (see wfEnv.sources).
    ADD COLUMN parent_sources text[] NOT NULL DEFAULT '{}',
    ADD CONSTRAINT agents_parent_call UNIQUE (parent_id, parent_seq, parent_index);

-- What a parent's end and a parent's kill look for: its children that have
-- not ended. Partial, because a long-lived parent accumulates ended children.
CREATE INDEX agents_children_live ON agents (parent_id)
    WHERE parent_id IS NOT NULL AND status NOT IN ('completed', 'failed', 'killed');
