-- An account's credentials epoch moves on whenever it's signed out everywhere: a password
-- change, a reset, or recovering it by confirming its address. Sessions and API tokens are
-- only made, and passwords only changed, for the epoch read when the request was
-- authenticated, so a sign-in that was already under way can't outlive the sign-out.
ALTER TABLE users ADD COLUMN credentials_epoch bigint NOT NULL DEFAULT 0;

-- Workspaces an account built before its address's owner recovered it, where it was the
-- only member. Nobody is a member any more, so nobody sees them; their GitHub
-- installations, notification channels and pending invitations were removed when they
-- were suspended. What still runs in them is for an operator to tear down.
ALTER TABLE workspaces ADD COLUMN suspended_at timestamptz;
