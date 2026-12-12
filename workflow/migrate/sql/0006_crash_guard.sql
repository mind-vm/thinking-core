-- Phases that started and neither committed nor returned: a worker died in
-- them (out of memory, a crash). The worker counts a phase in before it runs
-- and out again on every way it leaves alive, so what is left is the number
-- of deaths; an agent past Options.MaxCrashes is failed instead of re-run.
ALTER TABLE agents ADD COLUMN unfinished_phases int NOT NULL DEFAULT 0;
