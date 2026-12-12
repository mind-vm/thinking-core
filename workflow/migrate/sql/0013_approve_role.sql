-- The role an approval is for, when the question named one (approve() in a
-- workflow). NULL means the tenant's approver rules decide who may answer, as
-- they always did; a role here is the whole answer, so a rule that sends
-- payments to finance cannot widen or narrow a question the script addressed
-- to legal.
ALTER TABLE approvals ADD COLUMN role text;
