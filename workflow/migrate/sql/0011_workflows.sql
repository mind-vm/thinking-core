-- A definition is an agent (a model that writes scripts) or a workflow (a
-- script a person wrote, run durably). A workflow's code is part of its
-- immutable version, with a hash so that anything derived from the code (a
-- diagram, a review) can say which text it was derived from.
--
-- agents pins, per name a script may call with agent(), the version of the
-- agent definition that name means, resolved once at publish: a version
-- published later must not change what an old workflow does.
ALTER TABLE definitions
    ADD COLUMN kind        text NOT NULL DEFAULT 'agent' CHECK (kind IN ('agent', 'workflow')),
    ADD COLUMN description text NOT NULL DEFAULT '',
    ADD COLUMN code        text NOT NULL DEFAULT '',
    ADD COLUMN code_hash   text NOT NULL DEFAULT '',
    ADD COLUMN agents      json NOT NULL DEFAULT '{}';

-- stage is where a workflow instance stands, set by the commit of the phase
-- that reached it; output is what a workflow instance returned.
ALTER TABLE agents
    ADD COLUMN stage  text,
    ADD COLUMN output text;
