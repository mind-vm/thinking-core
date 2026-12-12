-- The first instances of a new version are watched: a version's watch stays
-- open until watch_count of them have completed (or someone ends it), and an
-- instance started while it is open is flagged, so its start, completion and
-- every failure reach the webhooks. There is no trial period that blocks
-- anything; watching only makes a bad new version visible early.
--
-- retired_at is set when a version is killed with `kill --version`: it can
-- start no more instances, or the next trigger would restart what was just
-- stopped.
ALTER TABLE definitions
    ADD COLUMN watch_count     int NOT NULL DEFAULT 20 CHECK (watch_count >= 0),
    ADD COLUMN watch_completed int NOT NULL DEFAULT 0,
    ADD COLUMN watch_ended_at  timestamptz,
    ADD COLUMN retired_at      timestamptz;

-- Versions that already exist were never announced as watched; opening a
-- watch on them at upgrade would flag every old agent's next instance.
UPDATE definitions SET watch_ended_at = created_at;

ALTER TABLE agents
    ADD COLUMN watched boolean NOT NULL DEFAULT false;
