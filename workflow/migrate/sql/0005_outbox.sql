-- Effects an agent's script asked for, delivered after the phase that asked
-- committed.
--
-- A row is written in the phase's own commit transaction, so it exists iff the
-- phase did: a phase that is fenced, dropped or rolled back leaves no intent,
-- and the re-run asks again. A script's call to the outside world cannot give
-- that guarantee itself, because it runs before the commit and a crash between
-- the two repeats it.
--
-- (agent_id, script_seq, call_index) names the call that asked, and idem_key
-- is the same name as text, the one a receiver can dedupe on: delivery is
-- at-least-once, since a worker can die after the effect and before it
-- records that it happened.
CREATE TABLE outbox (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   uuid        NOT NULL REFERENCES tenants ON DELETE CASCADE,
    agent_id    uuid        NOT NULL REFERENCES agents ON DELETE CASCADE,
    script_seq  bigint      NOT NULL,
    call_index  int         NOT NULL,
    name        text        NOT NULL,
    args        json        NOT NULL,
    idem_key    text        NOT NULL UNIQUE,
    status      text        NOT NULL CHECK (status IN ('pending', 'delivered', 'failed', 'cancelled')),
    attempts    int         NOT NULL DEFAULT 0,
    last_error  text,
    created_at  timestamptz NOT NULL DEFAULT now(),
    delivered_at timestamptz,
    UNIQUE (agent_id, script_seq, call_index)
);
