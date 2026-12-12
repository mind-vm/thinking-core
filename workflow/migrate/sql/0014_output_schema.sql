-- The shape an agent's final answer must have, when its author declared one.
-- NULL is no schema, which is every definition that exists today: nothing
-- about their prompts or their answers changes.
ALTER TABLE definitions ADD COLUMN output_schema json;
