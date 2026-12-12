-- People who act under a tenant without holding its token. The tenant token
-- stays the admin credential; a principal's token decides approvals and answers
-- inputs only, and only for calls whose roles it holds. As with tenants, only
-- the token's hash is stored.
CREATE TABLE principals (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   uuid NOT NULL REFERENCES tenants ON DELETE CASCADE,
    name        text NOT NULL,
    token_hash  bytea UNIQUE NOT NULL,
    roles       text[] NOT NULL DEFAULT '{}',
    created_at  timestamptz NOT NULL DEFAULT now(),
    -- Revoked, not deleted: decided_by names a principal in the record, and a
    -- name that could be reissued would let a new person inherit that history.
    revoked_at  timestamptz,
    UNIQUE (tenant_id, name)
);
