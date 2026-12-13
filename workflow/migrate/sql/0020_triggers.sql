-- What starts a workflow by itself. A definition's triggers are part of the
-- version (an immutable record of what was published), and the cron ones are
-- also rows of their own: a schedule has state (the next slot) that a version
-- cannot hold.
ALTER TABLE definitions ADD COLUMN triggers json NOT NULL DEFAULT '{}';

-- One row per scheduled trigger of a definition; PutDefinition keeps it in
-- step with the latest version. source_version is the version a slot starts:
-- the latest at publish, so a killed version is refused rather than skipped
-- over silently.
CREATE TABLE cron_triggers (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id        uuid NOT NULL REFERENCES tenants ON DELETE CASCADE,
    definition_id    text NOT NULL,
    name             text NOT NULL,
    schedule         text NOT NULL,
    tz               text NOT NULL,
    input            json NOT NULL,
    overlap          text NOT NULL CHECK (overlap IN ('skip', 'allow')),
    missed           text NOT NULL CHECK (missed IN ('once', 'skip')),
    source_version   int NOT NULL,
    next_fire_at     timestamptz NOT NULL,
    last_instance_id uuid,
    created_at       timestamptz NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, definition_id, name)
);
-- The tick looks for what is due, across every tenant.
CREATE INDEX cron_triggers_due ON cron_triggers (next_fire_at);

-- One row per slot that was decided, whatever the decision. The key is the
-- second guard (after the row lock) that a slot is acted on once.
CREATE TABLE trigger_runs (
    trigger_id  uuid NOT NULL REFERENCES cron_triggers ON DELETE CASCADE,
    slot        timestamptz NOT NULL,
    status      text NOT NULL CHECK (status IN ('started', 'skipped_overlap', 'refused', 'missed')),
    reason      text NOT NULL DEFAULT '',
    instance_id uuid,
    -- How many earlier slots this one stands for (missed = once).
    missed      int NOT NULL DEFAULT 0,
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (trigger_id, slot)
);
