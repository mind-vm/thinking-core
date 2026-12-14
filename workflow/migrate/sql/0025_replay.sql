-- Replays (ADR-0033): a third kind of simulation, one that answers a new
-- version of a workflow from an ended instance's recorded calls. It lives in
-- the simulations tables like a shadow run (same queue, quota and worker), so
-- the only schema change is letting the kind be named. The constraint is the
-- unnamed column check 0024 added; Postgres called it simulations_kind_check.
ALTER TABLE simulations DROP CONSTRAINT simulations_kind_check;
ALTER TABLE simulations
    ADD CONSTRAINT simulations_kind_check CHECK (kind IN ('scenario', 'shadow', 'replay'));
