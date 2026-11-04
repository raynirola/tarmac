-- Redeploys and rollbacks reuse an image, and now keep the source archive it was built
-- from, so they can be rebuilt and promoted. Backfill the ones made before that.
UPDATE deployments d SET source_key = src.source_key
FROM deployments src
WHERE d.source_key = '' AND d.image <> '' AND src.image = d.image AND src.source_key <> '';
