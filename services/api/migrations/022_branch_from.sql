-- A database cloned with its data (branch.go) copies it from this service before it's
-- first reported ready; cleared once copied. Kept in the row so a restart mid-provisioning
-- still copies it.
ALTER TABLE services ADD COLUMN branch_from text;
