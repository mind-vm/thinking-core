-- What a third party started an instance with (a webhook), kept apart from
-- the run's first message. The message is a constant so that nothing the
-- sender wrote counts as text a person typed; the taint check reads this
-- column instead, as a source. Stored redacted, like every other record of
-- what an instance was told.
--
-- Null for an instance a person or a trigger started: absent is the common
-- case and means "nothing foreign was handed in".
ALTER TABLE agents ADD COLUMN foreign_input json;
