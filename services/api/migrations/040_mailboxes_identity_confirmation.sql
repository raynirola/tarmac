-- Mailboxes (mailbox.go): the inbox an address reaches, stored next to every account,
-- confirmation link and invitation, so the limits on email and sign-ups count every
-- variant of an address together. ascii_mailbox is mailboxKey for plain-ASCII
-- addresses; the API fills in the rest (Unicode domains) when it starts.
CREATE FUNCTION ascii_mailbox(email text) RETURNS text LANGUAGE sql IMMUTABLE AS $$
	WITH a AS (SELECT lower(btrim(email)) AS e),
	p AS (
		SELECT CASE WHEN position('@' IN e) > 0 THEN substring(e FROM '^(.*)@') ELSE e END AS local,
		       CASE WHEN position('@' IN e) > 0 THEN regexp_replace(substring(e FROM '@([^@]*)$'), '\.$', '') ELSE '' END AS domain
		FROM a
	)
	SELECT CASE WHEN domain IN ('gmail.com', 'googlemail.com')
		THEN replace(split_part(local, '+', 1), '.', '') || '@gmail.com'
		ELSE split_part(local, '+', 1) || '@' || domain END
	FROM p
$$;

ALTER TABLE users ADD COLUMN mailbox text;
ALTER TABLE email_verifications ADD COLUMN mailbox text;
ALTER TABLE invitations ADD COLUMN mailbox text;
UPDATE users SET mailbox = ascii_mailbox(email);
UPDATE email_verifications SET mailbox = ascii_mailbox(email);
UPDATE invitations SET mailbox = ascii_mailbox(email);
CREATE INDEX users_mailbox_idx ON users (mailbox, created_at DESC);
CREATE INDEX email_verifications_mailbox_idx ON email_verifications (mailbox, created_at DESC);
CREATE INDEX invitations_mailbox_idx ON invitations (mailbox, created_at DESC);

-- A GitHub sign-in link is unconfirmed after a password reset or recovery: whoever had
-- the account may have linked their own GitHub account as a way back in. Signing in
-- through an unconfirmed link takes the account's password once (or GitHub's verified
-- email matching the account's confirmed one), which confirms it again.
ALTER TABLE user_identities ADD COLUMN confirmed boolean NOT NULL DEFAULT true;
