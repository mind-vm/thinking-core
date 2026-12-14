-- An idempotency key names one request, not just one case: the same key with
-- another kind of write, or another body, is a caller's mistake, and answering
-- it with the first request's result would hide that. Null for rows written
-- before this migration, which are matched by case only, as they were.
ALTER TABLE authoring_writes ADD COLUMN kind text, ADD COLUMN body_hash text;
ALTER TABLE authoring_cases ADD COLUMN idem_kind text, ADD COLUMN idem_hash text;
ALTER TABLE proposals ADD COLUMN idem_kind text, ADD COLUMN idem_hash text;
