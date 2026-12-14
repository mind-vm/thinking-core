-- Authoring cases and proposals (ADR-0034). A proposal is not a definition
-- version: a definition version is live the moment it is inserted, so a draft
-- that waits for a person needs a table of its own. Publishing is a separate
-- step that goes through the ordinary definition path.
--
-- 0025 is the replay migration of another line of work; the numbers need not
-- be contiguous, only unique.

-- A case is the conversation about one definition: what it is for (intent),
-- the criteria a person confirmed before any code existed, and the scenarios
-- written against them.
CREATE TABLE authoring_cases (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     uuid NOT NULL REFERENCES tenants ON DELETE CASCADE,
    definition_id text NOT NULL,
    -- The latest version when the case opened, 0 for a new definition: what a
    -- proposal is later checked against, so a version published in between is
    -- noticed instead of overwritten.
    base_version  int  NOT NULL,
    intent        text NOT NULL,
    criteria      json NOT NULL DEFAULT '[]',
    -- The names the scenario writer may use without seeing code.
    interface     json NOT NULL DEFAULT '{}',
    -- What a person confirms: the confirmation names this hash, so it cannot
    -- cover criteria that changed after the person looked.
    criteria_hash text NOT NULL,
    status        text NOT NULL DEFAULT 'criteria' CHECK (status IN ('criteria', 'confirmed', 'closed')),
    opened_by     text NOT NULL,
    -- The workflow instance that is told when the criteria are confirmed. Set
    -- null, not cascaded: the case outlives the instance that opened it.
    owner_instance uuid REFERENCES agents ON DELETE SET NULL,
    confirmed_by  text,
    confirmed_at  timestamptz,
    scenarios     json NOT NULL DEFAULT '[]',
    idem_key      text,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, idem_key)
);
CREATE INDEX authoring_cases_tenant ON authoring_cases (tenant_id, created_at DESC);

-- A proposal is one revision of a draft for a case. Everything its check
-- depends on is snapshotted here, so the check and the publish judge the same
-- thing however the tenant changes meanwhile.
CREATE TABLE proposals (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     uuid NOT NULL REFERENCES tenants ON DELETE CASCADE,
    case_id       uuid NOT NULL REFERENCES authoring_cases ON DELETE CASCADE,
    revision      int  NOT NULL,
    proposed_by   text NOT NULL,
    definition    json NOT NULL,
    -- The agents the draft calls, pinned as name@version when it was proposed.
    agents        json NOT NULL DEFAULT '{}',
    policy        json,
    scenarios     json NOT NULL DEFAULT '[]',
    base_version  int  NOT NULL,
    code_hash     text NOT NULL,
    status        text NOT NULL DEFAULT 'checking'
                  CHECK (status IN ('checking', 'ready', 'blocked', 'published', 'declined', 'stale')),
    check_report  json,
    failure       text,
    published_version int,
    decided_by    text,
    decided_at    timestamptz,
    decline_reason text,
    idem_key      text,
    created_at    timestamptz NOT NULL DEFAULT now(),
    checked_at    timestamptz,
    UNIQUE (case_id, revision),
    UNIQUE (tenant_id, idem_key)
);
CREATE INDEX proposals_tenant ON proposals (tenant_id, created_at DESC);

-- A retried write (add criteria, submit scenarios, revise) must be the same
-- write. The key is claimed in the write's transaction.
CREATE TABLE authoring_writes (
    tenant_id  uuid NOT NULL REFERENCES tenants ON DELETE CASCADE,
    idem_key   text NOT NULL,
    case_id    uuid NOT NULL REFERENCES authoring_cases ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, idem_key)
);

-- The engine sends a signal of its own when criteria are confirmed; a workflow
-- tells it from a person's by this source.
ALTER TABLE signals DROP CONSTRAINT signals_source_check;
ALTER TABLE signals ADD CONSTRAINT signals_source_check CHECK (source IN ('api', 'webhook', 'engine'));
