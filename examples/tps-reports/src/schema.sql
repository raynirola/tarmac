-- Initech shared schema. tps-reports and cover-sheets share one Postgres database and
-- each runs this file on start (under advisory lock 7357). Keep both copies identical.
CREATE TABLE IF NOT EXISTS tps_reports (
  id          BIGSERIAL PRIMARY KEY,
  title       TEXT NOT NULL,
  author      TEXT NOT NULL,
  department  TEXT NOT NULL,
  period      TEXT NOT NULL,
  priority    TEXT NOT NULL DEFAULT 'normal' CHECK (priority IN ('low', 'normal', 'high', 'urgent')),
  body        TEXT NOT NULL DEFAULT '',
  status      TEXT NOT NULL DEFAULT 'submitted' CHECK (status IN ('submitted', 'reviewed', 'approved', 'sent_back')),
  reviewer    TEXT,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS tps_reports_status_idx ON tps_reports (status);
CREATE INDEX IF NOT EXISTS tps_reports_created_idx ON tps_reports (created_at DESC);

CREATE TABLE IF NOT EXISTS tps_report_events (
  id          BIGSERIAL PRIMARY KEY,
  report_id   BIGINT NOT NULL REFERENCES tps_reports (id) ON DELETE CASCADE,
  action      TEXT NOT NULL,
  from_status TEXT,
  to_status   TEXT NOT NULL,
  actor       TEXT NOT NULL,
  comment     TEXT NOT NULL DEFAULT '',
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS tps_report_events_report_idx ON tps_report_events (report_id, created_at);

CREATE TABLE IF NOT EXISTS cover_sheets (
  id          BIGSERIAL PRIMARY KEY,
  report_id   BIGINT REFERENCES tps_reports (id) ON DELETE SET NULL,
  serial      TEXT NOT NULL UNIQUE,
  template    TEXT NOT NULL,
  paper       TEXT NOT NULL DEFAULT 'a4',
  title       TEXT NOT NULL,
  author      TEXT NOT NULL,
  department  TEXT NOT NULL,
  period      TEXT NOT NULL,
  priority    TEXT NOT NULL DEFAULT 'normal',
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS cover_sheets_created_idx ON cover_sheets (created_at DESC);
