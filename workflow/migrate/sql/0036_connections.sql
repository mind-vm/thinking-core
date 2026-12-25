-- Waiting for a connection to be signed in again.
--
-- The engine knows a connection only by the name the application gives it.
-- ready_seq counts the tenant's "it works again": a call that failed while that
-- was being said must notice it, or it would wait for a word already spoken
-- (see connections.go). needed is only there to report the first failure and
-- not every one after it; who really waits is in agents and outbox.
CREATE TABLE connections (
    tenant_id  uuid   NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    name       text   NOT NULL,
    needed     boolean NOT NULL DEFAULT false,
    needed_at  timestamptz,
    ready_seq  bigint NOT NULL DEFAULT 0,
    PRIMARY KEY (tenant_id, name)
);
ALTER TABLE outbox ADD COLUMN connection text;
ALTER TABLE outbox DROP CONSTRAINT outbox_status_check;
ALTER TABLE outbox ADD CONSTRAINT outbox_status_check
    CHECK (status IN ('pending', 'delivered', 'failed', 'cancelled', 'unclear', 'blocked'));
CREATE INDEX outbox_blocked ON outbox (tenant_id, connection) WHERE status = 'blocked';
