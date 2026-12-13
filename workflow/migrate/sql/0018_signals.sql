-- Signals: messages an outside party sends to one live instance, buffered until
-- a signal(name) of the instance takes them (ADR-0030).
--
-- A signal is bound to the instance at send time, so it outlives continueAsNew
-- (same row) and is never offered to a later instance with the same business
-- key. consumed_seq/consumed_index name the call that took it; the unique pair
-- is what lets a wait take at most one signal even if two transactions decided
-- at once (the instance row lock is the first line, this is the second).
--
-- ON DELETE CASCADE because a signal means nothing without its instance.
CREATE TABLE signals (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id       uuid   NOT NULL REFERENCES tenants,
    agent_id        uuid   NOT NULL REFERENCES agents ON DELETE CASCADE,
    name            text   NOT NULL,
    payload         json   NOT NULL,
    -- of the payload as sent (before redaction), so a retry with the same
    -- idempotency key can be told from a different message under it
    payload_hash    bytea  NOT NULL,
    source          text   NOT NULL CHECK (source IN ('api', 'webhook')),
    sent_by         text   NOT NULL DEFAULT '',
    idempotency_key text,
    created_at      timestamptz NOT NULL DEFAULT now(),
    consumed_at     timestamptz,
    consumed_seq    bigint,
    consumed_index  int,
    CONSTRAINT signals_idempotency UNIQUE (tenant_id, idempotency_key),
    CONSTRAINT signals_consumed_by UNIQUE (agent_id, consumed_seq, consumed_index),
    CHECK ((consumed_at IS NULL) = (consumed_seq IS NULL) AND (consumed_at IS NULL) = (consumed_index IS NULL))
);
CREATE INDEX signals_pending ON signals (agent_id, name, id) WHERE consumed_at IS NULL;

-- The business key an instance can be addressed by. Unique among the live
-- instances of a definition, so a key names one instance at a time and is free
-- again once that one ended.
ALTER TABLE agents ADD COLUMN correlation_key text;
CREATE UNIQUE INDEX agents_correlation_key ON agents (tenant_id, definition_id, correlation_key)
    WHERE correlation_key IS NOT NULL AND status NOT IN ('completed', 'failed', 'killed');

-- The signal names a version's code waits for, read from its code at publish.
-- A signal for a name outside this list is refused at the door.
ALTER TABLE definitions ADD COLUMN signals text[] NOT NULL DEFAULT '{}';
