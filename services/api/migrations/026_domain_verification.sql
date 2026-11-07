-- Custom domains need proof of ownership: a new one is pending until a DNS TXT record
-- _tarmac-challenge.<hostname> holds its verification token. Only verified domains are
-- routed (and so get certificates). *.localhost names, for local development, are
-- verified when added.
ALTER TABLE domains ADD COLUMN verification_token text NOT NULL DEFAULT '';
ALTER TABLE domains ADD COLUMN verified_at timestamptz;

-- Domains added before this had no proof: only <name>.localhost ones stay verified.
UPDATE domains SET verified_at = created_at WHERE hostname ~ '^[a-z0-9-]+\.localhost$';
UPDATE domains SET verification_token = replace(gen_random_uuid()::text, '-', '');

-- Several apps can claim a hostname while it's pending, so a squatter can't block its
-- owner; the first to verify it gets it, and the other claims are dropped.
ALTER TABLE domains DROP CONSTRAINT domains_pkey;
ALTER TABLE domains ADD PRIMARY KEY (hostname, service_id);
CREATE UNIQUE INDEX domains_verified_key ON domains (hostname) WHERE verified_at IS NOT NULL;
