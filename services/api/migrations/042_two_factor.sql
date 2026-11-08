-- Two-factor authentication (second_factor.go): every account signs in with a password
-- or GitHub and then a second factor, an authenticator app (TOTP) or a passkey, or with
-- a passkey alone. Sessions and API tokens made before this weren't made that way, so
-- they all end: everyone signs in again, and enrolls a factor as they do.
DELETE FROM sessions;
DELETE FROM api_tokens;

-- When the credential's user last proved both factors: a session's sign-in (or a later
-- check on the account page), and an API token's sign-in. Tokens made by other tokens,
-- and by approving a CLI sign-in in the browser, have none. Changing factors, the
-- password or making tokens takes a recent one.
ALTER TABLE sessions ADD COLUMN verified_at timestamptz NOT NULL DEFAULT now();
ALTER TABLE api_tokens ADD COLUMN verified_at timestamptz;

-- Each account's data key, wrapped by the platform master key like a workspace's
-- (crypto_keys.go). It encrypts the account's own secrets: its TOTP secrets.
CREATE TABLE user_keys (
	user_id       text PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
	master_key_id text NOT NULL,
	wrapped_key   bytea NOT NULL,
	created_at    timestamptz NOT NULL DEFAULT now(),
	rewrapped_at  timestamptz
);

-- Authenticator apps. One counts once its first code is entered (confirmed_at);
-- last_step is the latest 30-second step a code was used for, so none is used twice.
CREATE TABLE totp_devices (
	id           text PRIMARY KEY,
	user_id      text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	name         text NOT NULL,
	secret       text NOT NULL, -- sealed (kind totp-secret)
	last_step    bigint NOT NULL DEFAULT 0,
	confirmed_at timestamptz,
	created_at   timestamptz NOT NULL DEFAULT now(),
	last_used_at timestamptz
);
CREATE INDEX totp_devices_user ON totp_devices (user_id);

-- Passkeys (WebAuthn credentials), each for the host (relying party) it was made on.
CREATE TABLE passkeys (
	id               text PRIMARY KEY,
	user_id          text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	name             text NOT NULL,
	rp_id            text NOT NULL,
	credential_id    bytea NOT NULL UNIQUE,
	public_key       bytea NOT NULL,
	sign_count       bigint NOT NULL DEFAULT 0,
	transports       text[] NOT NULL DEFAULT '{}',
	aaguid           bytea,
	backup_eligible  boolean NOT NULL DEFAULT false,
	backup_state     boolean NOT NULL DEFAULT false,
	attestation_type text NOT NULL DEFAULT '',
	created_at       timestamptz NOT NULL DEFAULT now(),
	last_used_at     timestamptz
);
CREATE INDEX passkeys_user ON passkeys (user_id);

-- Single-use recovery codes, as SHA-256 hashes.
CREATE TABLE recovery_codes (
	user_id    text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	code_hash  text NOT NULL,
	used_at    timestamptz,
	created_at timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (user_id, code_hash)
);

-- Sign-ins waiting for their second factor (or for a first one to be enrolled): a
-- dashboard browser's (kind session, its cookie's hash bound to the host like a
-- session's) or an API challenge's (kind api). enrolled says a factor was just enrolled
-- in it, so it only waits for its recovery codes to be seen.
CREATE TABLE pending_sign_ins (
	token_hash   text PRIMARY KEY,
	user_id      text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	kind         text NOT NULL,
	first_factor text NOT NULL, -- password or github
	next         text NOT NULL DEFAULT '/',
	enrolled     boolean NOT NULL DEFAULT false,
	failures     integer NOT NULL DEFAULT 0,
	created_at   timestamptz NOT NULL DEFAULT now(),
	expires_at   timestamptz NOT NULL
);
CREATE INDEX pending_sign_ins_user ON pending_sign_ins (user_id);
