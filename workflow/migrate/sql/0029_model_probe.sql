-- Model probes on the server (ADR-0036): a scenario run N times on the real
-- model, against a budget of its own.

-- Null: the tenant has no probe budget and every server-side probe is refused,
-- as for shadow runs. A probe is a loop a CI job can repeat, so it must not
-- spend from the budget kept for the checks before go-live, nor the reverse.
ALTER TABLE tenants ADD COLUMN probe_budget_micros_month bigint;

-- One ledger, told apart by kind. Rows from before this are shadow spend, which
-- is what the default says. The primary key changes with the column: the
-- shadow meter's upsert names its conflict target, and the same release changes
-- it to (tenant_id, period_start, kind).
ALTER TABLE simulation_usage
    ADD COLUMN kind text NOT NULL DEFAULT 'shadow' CHECK (kind IN ('shadow', 'probe'));
ALTER TABLE simulation_usage DROP CONSTRAINT simulation_usage_pkey;
ALTER TABLE simulation_usage ADD PRIMARY KEY (tenant_id, period_start, kind);

-- How many of the runs must pass for a probe to be met; null for every other
-- simulation. Stored beside the scenario so the verdict is read from the row
-- and not recomputed from a file that may have been edited since.
-- NOT VALID: no scan under the lock; new and updated rows are still checked.
ALTER TABLE simulations ADD COLUMN pass_required int;
ALTER TABLE simulations ADD CONSTRAINT simulations_pass_required_probe
    CHECK (pass_required IS NULL OR (kind = 'scenario' AND pass_required BETWEEN 0 AND runs)) NOT VALID;

-- The review looks up the latest probe of each pinned agent.
CREATE INDEX simulations_probe_idx ON simulations (tenant_id, (definition->>'id'), created_at DESC)
    WHERE pass_required IS NOT NULL;
