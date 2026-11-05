-- The port an app listens on (0: $PORT, 8080), autoscaling bounds and targets, and
-- scale-to-zero: an app with sleep_after_s > 0 is stopped after that long without
-- requests, and woken by the next one.
ALTER TABLE services
	ADD COLUMN port integer NOT NULL DEFAULT 0,
	ADD COLUMN min_replicas integer NOT NULL DEFAULT 0,
	ADD COLUMN max_replicas integer NOT NULL DEFAULT 0,
	ADD COLUMN target_cpu integer NOT NULL DEFAULT 0,
	ADD COLUMN target_rps integer NOT NULL DEFAULT 0,
	ADD COLUMN sleep_after_s integer NOT NULL DEFAULT 0,
	ADD COLUMN sleeping boolean NOT NULL DEFAULT false;
