-- Variables are readable by developers unless marked secret: a secret's value is hidden
-- once set (dashboard, API, CLI), though services get it like any other. Every value
-- stays encrypted at rest either way.
ALTER TABLE variables ADD COLUMN secret boolean NOT NULL DEFAULT false;
