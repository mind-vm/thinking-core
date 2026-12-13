-- Which way each when() of a workflow instance's run was seen to go, one row
-- per place and outcome: the same exactly-once device as call_accounts. A
-- script that waited is re-run from the top and every earlier when() reports
-- itself again, so whether a report is news is decided by the insert, never by
-- scanning the feed; the "branch" event is written only for a row that was new.
--
-- The key has the value in it, so a when() a loop evaluates a thousand times
-- is two rows at most, and "both ways were seen here" is simply two rows. No
-- visit count is kept on purpose: how often a node ran is shown from its
-- calls, and a count here would have to be updated by every replay.
--
-- ON DELETE CASCADE because the rows mean nothing without the instance.
CREATE TABLE branch_accounts (
    agent_id uuid    NOT NULL REFERENCES agents ON DELETE CASCADE,
    run_id   text    NOT NULL,
    line     int     NOT NULL,
    col      int     NOT NULL,
    value    boolean NOT NULL,
    label    text    NOT NULL,
    PRIMARY KEY (agent_id, run_id, line, col, value)
);
