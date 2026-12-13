-- What a third party signs its calls to /hooks/{tenant} with. Kept in clear
-- like webhooks.secret: the check is an HMAC over it, so the engine needs the
-- value itself. Shown once, at creation. A rotation gives the old secret an
-- expiry instead of deleting it, so a sender can switch over without a gap.
CREATE TABLE inbound_secrets (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id  uuid NOT NULL REFERENCES tenants ON DELETE CASCADE,
    secret     text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz
);
CREATE INDEX inbound_secrets_tenant ON inbound_secrets (tenant_id);

-- One row per verified message id. It is what makes a sender's retry the same
-- message: the same id and body get the stored answer, the same id with another
-- body is refused. Purged by the sweep after seven days, longer than any
-- sender's retry schedule.
CREATE TABLE inbound_messages (
    tenant_id   uuid NOT NULL REFERENCES tenants ON DELETE CASCADE,
    message_id  text NOT NULL,
    body_hash   bytea NOT NULL,
    response    json NOT NULL,
    received_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, message_id)
);
CREATE INDEX inbound_messages_received ON inbound_messages (received_at);
