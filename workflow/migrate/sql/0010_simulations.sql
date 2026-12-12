-- A simulation runs an agent against a scripted world, in memory, in a River
-- job of its own. These two tables are all it writes: it never touches agents,
-- steps, approvals, outbox, events or webhook_deliveries, which is how a test
-- of an agent cannot become a real mail, a real webhook or a paused tenant.
CREATE TABLE simulations (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   uuid NOT NULL REFERENCES tenants ON DELETE CASCADE,
    created_by  text NOT NULL,
    -- The scenario as submitted, normalised to JSON: the job reads this, not
    -- the request, so a retry on another process runs the same thing.
    scenario    json NOT NULL,
    -- Snapshots, taken at POST. A definition published or a policy changed
    -- afterwards must not change what this simulation proves.
    definition  json NOT NULL,
    policy      json NOT NULL,
    runs        int  NOT NULL CHECK (runs BETWEEN 1 AND 100),
    -- failed is for a simulation that could not be carried out as a whole;
    -- a run that errors is a run row with status error and the simulation is
    -- still done.
    status      text NOT NULL CHECK (status IN ('queued', 'running', 'done', 'failed')),
    -- How many runs passed. Null until the simulation is done.
    passed      int,
    failure     text,
    -- Its own ledger, never the agents' budget: a test must not pause
    -- production, and production spend must not block tests. Zero while only
    -- scripted models exist; enforced once model probes do.
    cost_micros bigint NOT NULL DEFAULT 0,
    created_at  timestamptz NOT NULL DEFAULT now(),
    started_at  timestamptz,
    finished_at timestamptz
);
CREATE INDEX simulations_tenant ON simulations (tenant_id, created_at DESC);
-- The quota counts these on every POST.
CREATE INDEX simulations_active ON simulations (tenant_id) WHERE status IN ('queued', 'running');

CREATE TABLE simulation_runs (
    simulation_id uuid NOT NULL REFERENCES simulations ON DELETE CASCADE,
    run           int  NOT NULL,
    passed        boolean NOT NULL,
    report        json NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    -- A retried job inserts the same run again; the key makes that a no-op,
    -- so finalising happens once however often a job runs.
    PRIMARY KEY (simulation_id, run)
);
