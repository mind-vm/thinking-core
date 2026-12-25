-- An open question that is reminded of, handed on and postponed.
--
-- role stays the one who is asked now; roles are all who may answer: a hand-over
-- adds a role and takes none away, and a late yes of the first person beats
-- none. NULL is a row from before, where role is the only one. stage counts the
-- hand-overs. remind_at is NULL when no reminder is due (any more).
-- postponed_ms is how much of the allowed postponing is used.
ALTER TABLE approvals
    ADD COLUMN roles        text[],
    ADD COLUMN stage        int    NOT NULL DEFAULT 0,
    ADD COLUMN remind_at    timestamptz,
    ADD COLUMN postponed_ms bigint NOT NULL DEFAULT 0;
