-- Taking back what is no longer needed: a question nobody has answered yet,
-- and a delivery nobody has begun.
--
-- 'withdrawn' is a status of its own and not 'denied', because nobody said no:
-- the customer was called, the matter is settled. Only decision 'cancel' tells
-- a delivery a person took back from one a kill cancelled.
ALTER TABLE approvals DROP CONSTRAINT approvals_status_check;
ALTER TABLE approvals ADD CONSTRAINT approvals_status_check
    CHECK (status IN ('pending', 'approved', 'denied', 'expired', 'abandoned', 'withdrawn'));
ALTER TABLE outbox DROP CONSTRAINT outbox_decision_check;
ALTER TABLE outbox ADD CONSTRAINT outbox_decision_check
    CHECK (decision IN ('performed', 'retry', 'abandon', 'cancel'));
