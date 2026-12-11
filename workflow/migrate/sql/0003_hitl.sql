-- Records a person acts on. Both are made in the commit that stores the
-- suspension they answer, so an agent never waits without one.

-- (agent_id, script_seq, call_index) is the call the script is suspended at;
-- the unique key is what makes a repeated suspension commit insert nothing
-- instead of a second question for the same call.
CREATE TABLE approvals (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id       uuid NOT NULL,
    agent_id        uuid NOT NULL REFERENCES agents ON DELETE CASCADE,
    script_seq      bigint NOT NULL,
    call_index      int NOT NULL,
    func            text NOT NULL,
    class           text NOT NULL,
    question        text NOT NULL,
    reason          text NOT NULL DEFAULT '',
    targets         text[] NOT NULL DEFAULT '{}',
    -- The suspension payload after redaction, arguments included.
    payload         json NOT NULL,
    -- The script the call belongs to, so an approver sees what surrounds it.
    script          text NOT NULL,
    status          text NOT NULL CHECK (status IN ('pending', 'approved', 'denied', 'expired', 'abandoned')),
    decided_by      text,
    decision_reason text,
    created_at      timestamptz NOT NULL DEFAULT now(),
    expires_at      timestamptz NOT NULL,
    decided_at      timestamptz,
    UNIQUE (agent_id, script_seq, call_index)
);
CREATE INDEX approvals_tenant_status ON approvals (tenant_id, status, created_at);

CREATE TABLE inputs (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   uuid NOT NULL,
    agent_id    uuid NOT NULL REFERENCES agents ON DELETE CASCADE,
    script_seq  bigint NOT NULL,
    call_index  int NOT NULL,
    request     json NOT NULL,
    status      text NOT NULL CHECK (status IN ('pending', 'answered', 'abandoned')),
    answer      json,
    answered_by text,
    created_at  timestamptz NOT NULL DEFAULT now(),
    answered_at timestamptz,
    UNIQUE (agent_id, script_seq, call_index)
);
CREATE INDEX inputs_tenant_status ON inputs (tenant_id, status, created_at);
