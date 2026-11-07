-- Console and shell commands were recorded in full in the audit log, which every member
-- can read, and they can hold secrets (connection URLs, tokens). Keep only the program
-- each ran, as commandName does now: the first word that isn't a VAR=value assignment,
-- without its directory, when that's a plain name; otherwise drop the command.
UPDATE audit_log a SET details = CASE
		WHEN x.name ~ '^[A-Za-z0-9._+-]{1,64}$' THEN jsonb_set(a.details, '{command}', to_jsonb(x.name))
		ELSE a.details - 'command'
	END
FROM (
	SELECT id, regexp_replace(substring(details->>'command' FROM '^\s*(?:\S*=\S*\s+)*(\S+)'), '^.*/', '') AS name
	FROM audit_log WHERE details ? 'command'
) x
WHERE a.id = x.id;
