-- Where an instance came from, for audit: who or what started it. NULL means
-- unknown, not "api": rows from before this migration cannot be told apart, and
-- a partial backfill would make NULL mean two things. Taint stays on
-- foreign_input; nothing reads these columns to decide what is trusted.
ALTER TABLE agents ADD COLUMN origin text, ADD COLUMN origin_ref text, ADD COLUMN started_by text;

-- NOT VALID: no scan of existing rows under the table lock (they are NULL and
-- satisfy every check anyway); new and updated rows are still checked.
ALTER TABLE agents ADD CONSTRAINT agents_origin_known
	CHECK (origin IN ('api', 'cron', 'webhook', 'child', 'mcp')) NOT VALID;
ALTER TABLE agents ADD CONSTRAINT agents_origin_webhook_foreign
	CHECK (origin IS DISTINCT FROM 'webhook' OR foreign_input IS NOT NULL) NOT VALID;
ALTER TABLE agents ADD CONSTRAINT agents_origin_child_parent
	CHECK (origin IS NULL OR (origin = 'child') = (parent_id IS NOT NULL)) NOT VALID;
ALTER TABLE agents ADD CONSTRAINT agents_origin_ref_len
	CHECK (length(origin_ref) <= 200) NOT VALID;

CREATE INDEX agents_origin_idx ON agents (tenant_id, origin, created_at DESC) WHERE origin IS NOT NULL;
