-- Resource limits (CPU in cores, memory in MB; NULL means the service type's default),
-- the volume holding a database's data (NULL means tarmac-<id>-data; a major version upgrade
-- or a failover moves it to another), and automatic failover to a read replica.
ALTER TABLE services ADD COLUMN cpu_limit real, ADD COLUMN memory_limit_mb integer,
	ADD COLUMN data_volume text, ADD COLUMN failover boolean NOT NULL DEFAULT false;
