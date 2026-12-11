-- What a tenant has spent and how many phases it is running.

-- One row per tenant and UTC month. It is a ledger of money spent, written
-- outside the phase's commit: a phase that is dropped after its model call
-- (a kill, a fence, a budget pause) was still billed by the provider.
CREATE TABLE tenant_usage (
    tenant_id    uuid        NOT NULL REFERENCES tenants ON DELETE CASCADE,
    period_start date        NOT NULL,
    used_micros  bigint      NOT NULL DEFAULT 0,
    updated_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, period_start)
);

-- One row per running agent_phase job. A lease past expires_at belongs to a
-- worker that died without releasing it and is not counted, so a crash cannot
-- hold a tenant's slots forever. job_id keeps a job from releasing the lease
-- of a duplicate that River handed the same agent.
CREATE TABLE tenant_leases (
    tenant_id  uuid        NOT NULL REFERENCES tenants ON DELETE CASCADE,
    agent_id   uuid        NOT NULL,
    job_id     bigint      NOT NULL,
    expires_at timestamptz NOT NULL,
    PRIMARY KEY (tenant_id, agent_id)
);
