-- Databases interrupted while starting are resumed; one being restored to a point in time
-- can't be (its restore settings were in memory), so it's marked and fails clearly.
ALTER TABLE services ADD COLUMN restoring boolean NOT NULL DEFAULT false;
