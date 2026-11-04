-- Build cache and image retention: images of old deployments are cleaned up, keeping
-- what's live, in flight, and each service's latest few. A cleaned-up deployment can't
-- be rolled back to (its source can still be rebuilt).

ALTER TABLE deployments ADD COLUMN image_pruned_at timestamptz;
