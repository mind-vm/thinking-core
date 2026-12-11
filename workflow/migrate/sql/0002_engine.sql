-- The engine's own tables: who owns agents, what they are made from, where
-- each one stands, and the feed of what happened to them.

CREATE TABLE tenants (
    id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name                text NOT NULL,
    -- Only the hash is kept: the token is shown once, at creation.
    token_hash          bytea UNIQUE NOT NULL,
    budget_micros_month bigint,
    max_concurrent      int NOT NULL DEFAULT 4,
    policy              json NOT NULL DEFAULT '{}',
    created_at          timestamptz NOT NULL DEFAULT now()
);

-- A definition version is immutable: an agent started on version 3 keeps
-- running on version 3 whatever is published after it.
CREATE TABLE definitions (
    tenant_id         uuid NOT NULL REFERENCES tenants,
    id                text NOT NULL,
    version           int NOT NULL,
    model             text NOT NULL,
    system_prompt     text NOT NULL DEFAULT '',
    packs             text[] NOT NULL DEFAULT '{}',
    allow_irreversible text[] NOT NULL DEFAULT '{}',
    limits            json NOT NULL DEFAULT '{}',
    pricing           json NOT NULL DEFAULT '{}',
    created_at        timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id, version)
);

-- An agent is its session (same id, 1:1), plus where it stands.
--
-- epoch is bumped by anything from outside (pause, kill, resume) and
-- invalidates work in flight. version is bumped by every change at all, the
-- engine's own phase commits included: it is the fence that catches a second
-- worker which was handed the same agent (a job River rescued while the
-- first was still running) and has nothing to do with intent.
CREATE TABLE agents (
    id                 uuid PRIMARY KEY REFERENCES sessions ON DELETE CASCADE,
    tenant_id          uuid NOT NULL REFERENCES tenants,
    definition_id      text NOT NULL,
    definition_version int NOT NULL,
    status             text NOT NULL CHECK (status IN
        ('created','running','waiting','sleeping','paused','completed','failed','killed')),
    epoch              bigint NOT NULL DEFAULT 1,
    version            bigint NOT NULL DEFAULT 0,
    run_id             text NOT NULL DEFAULT '',
    -- why it waits (approval|input), or why it was paused (max_iterations|budget|...)
    waiting_reason     text,
    wake_at            timestamptz,
    -- the sandbox.Suspension the run is stopped at; its Call names what a resume answers
    suspension         json,
    -- the answer to that suspension, set by whoever decided, consumed by the next phase
    pending_resume     json,
    failure            text,
    budget_micros      bigint,
    budget_used_micros bigint NOT NULL DEFAULT 0,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (tenant_id, definition_id, definition_version) REFERENCES definitions
);
CREATE INDEX agents_tenant_status ON agents (tenant_id, status);

-- Messages waiting to start a run. A row is consumed in the commit of the
-- phase that started the run, so a phase that is dropped leaves it for the retry.
CREATE TABLE agent_inbox (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    agent_id      uuid NOT NULL REFERENCES agents ON DELETE CASCADE,
    body          text NOT NULL,
    initial_state json,
    created_at    timestamptz NOT NULL DEFAULT now(),
    consumed_at   timestamptz
);
CREATE INDEX agent_inbox_open ON agent_inbox (agent_id, id) WHERE consumed_at IS NULL;

-- What a reader of an agent sees, in order: one row per committed step and per
-- status change. id is the cursor for a stream to resume from.
CREATE TABLE events (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id  uuid NOT NULL,
    agent_id   uuid NOT NULL,
    seq        bigint,
    type       text NOT NULL,
    payload    json NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX events_agent_id ON events (agent_id, id);
