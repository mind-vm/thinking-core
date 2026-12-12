-- The account of each gated call of a workflow instance, one row per call:
-- (agent, seq, idx) is the same identity the call cache and the outbox use.
-- The row is what makes the "call" feed event exactly-once: a script that
-- waited is re-run from the top and every earlier call reports itself again,
-- and whether this report is news is decided by the insert (a new call) or by
-- the update that replaces a "suspended" account with its final one, never by
-- scanning the feed.
--
-- ON DELETE CASCADE because the rows mean nothing without the instance.
CREATE TABLE call_accounts (
    agent_id uuid   NOT NULL REFERENCES agents ON DELETE CASCADE,
    seq      bigint NOT NULL,
    idx      int    NOT NULL,
    verdict  text   NOT NULL,
    PRIMARY KEY (agent_id, seq, idx)
);
