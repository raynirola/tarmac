-- Who may create workspaces of their own when signups are by invitation only
-- (TARMAC_SIGNUP=invite): operators always may, and so may accounts with this flag: the
-- first account, people who signed up uninvited while signups were open, and anyone the
-- operator allows (`just allow-workspaces <email>`). Invited people work in the
-- workspaces that invited them.
ALTER TABLE users ADD COLUMN creates_workspaces boolean NOT NULL DEFAULT false;

-- Existing accounts: the first one and the operators. Anyone else on an invite-only
-- install is allowed by hand.
UPDATE users SET creates_workspaces = true
	WHERE operator OR id = (SELECT id FROM users ORDER BY created_at, id LIMIT 1);

-- Confirmation emails are limited per address, so they're counted by it.
CREATE INDEX email_verifications_email_idx ON email_verifications (email, created_at DESC);
