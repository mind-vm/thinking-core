-- The trace of the run the agent is in. A run takes many phases, often in
-- different jobs and processes; without a stored id each would start a trace
-- of its own and nothing would show them to be one run. Null when there is no
-- open run, or when the engine was given no TracerProvider.
ALTER TABLE agents ADD COLUMN trace_id text;
