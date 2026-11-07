-- Email verification. A password signup's address is unconfirmed until a link sent to it
-- is used (or a password reset through it). Until then the account can't accept
-- invitations, link a GitHub account, invite people or create more workspaces, and GitHub
-- sign-in never links to it by email.
ALTER TABLE users ADD COLUMN email_verified boolean NOT NULL DEFAULT false;

-- Existing accounts that already proved their address keep working: those made through
-- GitHub (its verified primary email; they have no password), the platform's operators,
-- and the first account. Everyone else confirms from the dashboard's banner.
UPDATE users SET email_verified = true
	WHERE password_hash IS NULL OR password_hash = '' OR operator
	OR id = (SELECT id FROM users ORDER BY created_at, id LIMIT 1);

-- Confirmation links (tmv_...), stored as SHA-256 hashes. Each works once, until it
-- expires, and only while the account still has the address it was sent to.
CREATE TABLE email_verifications (
	token_hash text PRIMARY KEY,
	user_id    text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	email      text NOT NULL,
	created_at timestamptz NOT NULL DEFAULT now(),
	expires_at timestamptz NOT NULL,
	used_at    timestamptz
);
CREATE INDEX email_verifications_user_idx ON email_verifications (user_id, created_at DESC);
