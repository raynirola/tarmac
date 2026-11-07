-- API tokens expire, and may be read-only (scope 'read': a viewer's reads, no changes).
-- Tokens made before this get the default lifetime, 90 days, from now; new ones get
-- TARMAC_TOKEN_DAYS unless asked otherwise.
ALTER TABLE api_tokens ADD COLUMN scope text NOT NULL DEFAULT 'full' CHECK (scope IN ('full', 'read'));
ALTER TABLE api_tokens ADD COLUMN expires_at timestamptz;
UPDATE api_tokens SET expires_at = now() + interval '90 days';
ALTER TABLE api_tokens ALTER COLUMN expires_at SET NOT NULL;
