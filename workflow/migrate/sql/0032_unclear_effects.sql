-- Deliveries that must not simply be repeated.
--
-- attempt_started_at is set, and committed, before an attempt begins, and
-- cleared when the attempt is known to have done nothing. A row that is picked
-- up with it set was left by a worker that died in the middle: the effect may
-- have happened. For most effects that means trying again under the same key;
-- an unrepeatable one becomes 'unclear' and waits for a person.
--
-- unrepeatable and class are stored with the intent, because the process that
-- answers the person's decision need not have the Effect registered.
-- attempt_limit is set when a person asks for another round of attempts;
-- attempts itself never goes back, since it tells two attempts apart.
ALTER TABLE outbox
    ADD COLUMN unrepeatable       boolean NOT NULL DEFAULT false,
    ADD COLUMN class              text    NOT NULL DEFAULT '',
    ADD COLUMN attempt_started_at timestamptz,
    ADD COLUMN attempt_limit      int,
    ADD COLUMN decided_by         text,
    ADD COLUMN decision           text CHECK (decision IN ('performed', 'retry', 'abandon')),
    ADD COLUMN decision_reason    text,
    ADD COLUMN decided_at         timestamptz;
ALTER TABLE outbox DROP CONSTRAINT outbox_status_check;
ALTER TABLE outbox ADD CONSTRAINT outbox_status_check
    CHECK (status IN ('pending', 'delivered', 'failed', 'cancelled', 'unclear'));
CREATE INDEX outbox_unclear ON outbox (tenant_id, created_at) WHERE status = 'unclear';
