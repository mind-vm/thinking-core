-- Diagram edits (ADR-0037): a change made in the diagram is a typed source
-- change that opens a case of its own, so it goes through the same criteria,
-- scenarios, check and publish as a change to the code.

-- origin tells a case that started from a person's words from one that started
-- from a diagram edit: the review reads differently for each, and only a
-- diagram case may take a follow-up edit.
ALTER TABLE authoring_cases
    ADD COLUMN origin text NOT NULL DEFAULT 'code' CHECK (origin IN ('code', 'diagram')),
    -- The case whose criteria and scenarios this one inherited. Set null, not
    -- cascaded: the copy is complete in itself and outlives its source.
    ADD COLUMN carried_from uuid REFERENCES authoring_cases ON DELETE SET NULL,
    -- Carried scenarios an author withdrew before the criteria were confirmed:
    -- who, when and which, so the review can say what no longer judges the draft.
    ADD COLUMN withdrawn json NOT NULL DEFAULT '[]';

-- A composite foreign key needs a key to point at: with it a row of another
-- tenant's case cannot be named by an edit, whatever a query forgot to filter.
ALTER TABLE authoring_cases ADD CONSTRAINT authoring_cases_tenant_id_id UNIQUE (tenant_id, id);
CREATE INDEX authoring_cases_carried_from ON authoring_cases (carried_from) WHERE carried_from IS NOT NULL;

-- One row per edit request of a diagram case. The row holds everything the
-- review shows (who, through what, which steps) and the whole draft the edit
-- produced, so a proposal made later judges exactly that code and not whatever
-- the case holds by then.
CREATE TABLE diagram_edits (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id      uuid NOT NULL REFERENCES tenants ON DELETE CASCADE,
    case_id        uuid NOT NULL,
    seq            int  NOT NULL,
    by_name        text NOT NULL,
    via            text NOT NULL CHECK (via IN ('api', 'mcp', 'cli')),
    -- The code the request was made against and the code it produced: a
    -- follow-up names the second, so it cannot be applied to a draft the
    -- caller never saw.
    base_code_hash text NOT NULL,
    code_hash      text NOT NULL,
    request        json NOT NULL,
    applied        json NOT NULL,
    definition     json NOT NULL,
    idem_key       text,
    idem_kind      text,
    idem_hash      text,
    created_at     timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (tenant_id, case_id) REFERENCES authoring_cases (tenant_id, id) ON DELETE CASCADE,
    UNIQUE (case_id, seq),
    UNIQUE (tenant_id, idem_key)
);

-- Which edit a proposal is the draft of; null for a proposal written by hand.
ALTER TABLE proposals ADD COLUMN diagram_edit uuid REFERENCES diagram_edits ON DELETE SET NULL;
CREATE INDEX proposals_diagram_edit ON proposals (diagram_edit) WHERE diagram_edit IS NOT NULL;

-- The carry looks up the proposal that published a version: by tenant and the
-- version it made, among published ones only.
CREATE INDEX proposals_published_version ON proposals (tenant_id, published_version, case_id) WHERE status = 'published';
