-- The definition version the instance's current run started with. version() in
-- a workflow script reads it, patched()-style: a branch written for "v3 and
-- later" must take the same side every time this run is replayed, however many
-- times the instance is later moved to another definition_version. Only the
-- commit that starts a run writes it, so moving the instance (a later
-- migration) does not change what the running script sees.
ALTER TABLE agents ADD COLUMN run_version int;
UPDATE agents SET run_version = definition_version;
ALTER TABLE agents ALTER COLUMN run_version SET NOT NULL;
