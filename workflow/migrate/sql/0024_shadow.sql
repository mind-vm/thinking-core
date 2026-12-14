-- Shadow runs (ADR-0032): a simulation that replays real instances' inputs
-- and reads production for the functions that declared it safe. They live in
-- the simulations tables, told apart by kind, so the queue, the quota and the
-- worker are the ones simulations already have; the role and the routes keep
-- them out of reach of whoever may only simulate.
ALTER TABLE simulations
    ADD COLUMN kind text NOT NULL DEFAULT 'scenario' CHECK (kind IN ('scenario', 'shadow')),
    -- The real instances replayed, snapshotted at POST through the Redactor:
    -- the job reads this, not the instances, which go on changing. An object
    -- per source so a member can be added without a migration.
    ADD COLUMN sources json,
    -- The hosts the run may really reach; each was one the tenant allows when
    -- the run was queued.
    ADD COLUMN hosts text[] NOT NULL DEFAULT '{}',
    -- A shadow report holds production data, so it is not kept: the sweep
    -- deletes the row once this has passed.
    ADD COLUMN expires_at timestamptz;
CREATE INDEX simulations_expiry ON simulations (expires_at) WHERE expires_at IS NOT NULL;

-- Null: the tenant has no shadow budget, and every shadow run is refused. A
-- real model spend nobody capped is not a default to fall into.
ALTER TABLE tenants ADD COLUMN shadow_budget_micros_month bigint;

-- What shadow runs spent per month. A ledger of its own and not a sum over
-- simulations.cost_micros: the sweep deletes expired runs, and the month's cap
-- must not loosen when it does. Apart from tenant_usage too: a test must not
-- pause production, and production spend must not block tests.
CREATE TABLE simulation_usage (
    tenant_id    uuid NOT NULL REFERENCES tenants ON DELETE CASCADE,
    period_start date NOT NULL,
    used_micros  bigint NOT NULL DEFAULT 0,
    updated_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, period_start)
);
