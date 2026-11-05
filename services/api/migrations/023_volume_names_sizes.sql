-- First-class volumes: a name people recognize (unique per service) and a size limit in
-- MB. The limit is soft: tarmac measures usage and warns as it fills; it doesn't stop writes.
ALTER TABLE volumes ADD COLUMN name text NOT NULL DEFAULT '';
ALTER TABLE volumes ADD COLUMN size_mb integer NOT NULL DEFAULT 5120;
UPDATE volumes v SET name = s.slug || '-' || replace(trim(both '/' from v.mount_path), '/', '-')
	FROM services s WHERE s.id = v.service_id;
CREATE UNIQUE INDEX volumes_service_name_idx ON volumes (service_id, name);
