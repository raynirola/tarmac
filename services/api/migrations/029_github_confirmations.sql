-- An installation's binding to a workspace is confirmed by an admin of its GitHub
-- account (the account itself, or an owner of the organization). Bindings made before
-- that was checked start unconfirmed: they can't be used for private repositories until
-- an admin connects them again.
ALTER TABLE github_installations ADD COLUMN confirmed_by_admin boolean NOT NULL DEFAULT false;

-- Previews made before secret variables were left out of previews of protected
-- environments are checked once at start-up, and their copies of those secrets removed
-- (github_preview.go). Previews made from now on start out checked.
ALTER TABLE pr_previews ADD COLUMN secrets_checked boolean NOT NULL DEFAULT false;
ALTER TABLE pr_previews ALTER COLUMN secrets_checked SET DEFAULT true;
