-- What a workflow's code is written in (ADR-0042). It is fixed with the
-- version: an instance waits for weeks, and the worker that wakes it must not
-- guess. Every definition stored before was JavaScript.
ALTER TABLE definitions ADD COLUMN language text NOT NULL DEFAULT 'javascript' CHECK (language <> '');
