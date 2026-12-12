-- Where a tenant wants to hear that something needs a person. An approval
-- that nobody knows about expires after the TTL; a webhook is how the one who
-- can decide finds out.
CREATE TABLE webhooks (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   uuid NOT NULL REFERENCES tenants ON DELETE CASCADE,
    url         text NOT NULL,
    -- Kept in clear: the signature is an HMAC over it, so the engine needs the
    -- value itself, not a hash. It is shown once, at creation, and never read
    -- back through the API.
    secret      text NOT NULL,
    events      text[] NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    -- Disabled, not deleted: a delivery in flight still names its webhook.
    disabled_at timestamptz
);
CREATE INDEX webhooks_tenant ON webhooks (tenant_id) WHERE disabled_at IS NULL;

-- One row per (subscriber, event), made in the transaction that made the
-- event, so a rolled-back event announces nothing and a committed one cannot
-- be missed by a crash between the commit and the send.
CREATE TABLE webhook_deliveries (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    webhook_id      uuid NOT NULL REFERENCES webhooks ON DELETE CASCADE,
    event_id        bigint NOT NULL REFERENCES events ON DELETE CASCADE,
    status          text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'delivered', 'failed')),
    attempts        int NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    last_error      text,
    delivered_at    timestamptz,
    UNIQUE (webhook_id, event_id)
);
CREATE INDEX webhook_deliveries_due ON webhook_deliveries (next_attempt_at) WHERE status = 'pending';
