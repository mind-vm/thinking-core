-- How long the contents of ended instances are kept.
--
-- A setting of its own and not a field of the definition: a definition's
-- versions never change, and how long a workflow's data may be kept must hold
-- for every instance of it, also of a version published before anyone asked.
-- definition_id '' is the tenant's default. No row keeps everything.
CREATE TABLE retention (
    tenant_id     uuid NOT NULL REFERENCES tenants ON DELETE CASCADE,
    definition_id text NOT NULL DEFAULT '',
    days          int  NOT NULL CHECK (days BETWEEN 1 AND 36500),
    set_by        text NOT NULL DEFAULT '',
    set_at        timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, definition_id)
);
-- erased_at says that an empty instance is empty because its contents were
-- erased, so that nobody takes it for one that did nothing.
ALTER TABLE agents ADD COLUMN erased_at timestamptz;
CREATE INDEX agents_erasable ON agents (tenant_id, updated_at)
    WHERE parent_id IS NULL AND erased_at IS NULL AND status IN ('completed', 'failed', 'killed');
