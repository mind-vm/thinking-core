-- review(): an approval whose content the person may change.
--
-- editable names the fields that may be changed and is NULL for an approve(),
-- which has none and is answered with a yes or a no. edits is what was changed,
-- field by field, after redaction; the original is in the payload, so the two
-- together say who sent what and who changed it.
ALTER TABLE approvals
    ADD COLUMN editable text[],
    ADD COLUMN edits    json;
