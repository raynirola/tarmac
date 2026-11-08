// Postgres's app account: a login role without superuser or any other special right
// that owns the app's database (and so its public schema, owned by pg_database_owner).
// The admin user the image creates (POSTGRES_USER, a superuser) is the platform's alone.

package engines

import "strings"

// AppUser is "app".
func (postgres) AppUser() string { return "app" }

// AppAccountCommands bring the app account in line (postgresAppAccountSQL), as the admin
// user over the local socket.
func (postgres) AppAccountCommands(c Credentials) [][]string {
	return [][]string{postgresSQL(c, postgresAppAccountSQL(c))}
}

// postgresSQL runs sql as the admin user in the app's database (postgresRunSQL).
func postgresSQL(c Credentials, sql string) []string {
	return []string{ExecEnv("TARMAC_SQL", sql), "sh", "-c", postgresRunSQL, "sh", c["user"], c["database"]}
}

// postgresRunSQL runs $TARMAC_SQL as user $1 in database $2: the SQL (which may set a
// password) comes in through the environment and reaches psql on stdin, so it's in no
// process's arguments.
const postgresRunSQL = `printf '%s\n' "$TARMAC_SQL" | psql -U "$1" -d "$2" -XAtq -v ON_ERROR_STOP=1 -f -`

// postgresAppAccountSQL creates the app role if it isn't there, sets its rights (LOGIN
// and nothing else: no superuser, roles, databases, replication or bypassing row
// security) and password, and gives it the database. Tables, sequences and types the
// admin user makes in it (a restore, before postgresRestoredSQL) are the app's to use
// through default privileges; functions aren't, since some extensions keep theirs from
// everyone on purpose (raw page or file access).
func postgresAppAccountSQL(c Credentials) string {
	return postgresReplacer(c).Replace(`DO $$BEGIN
  IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = {app_lit}) THEN CREATE ROLE {app}; END IF;
END$$;
ALTER ROLE {app} WITH LOGIN NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION NOBYPASSRLS PASSWORD {app_password};
ALTER DATABASE {database} OWNER TO {app};
ALTER DEFAULT PRIVILEGES FOR ROLE {admin} GRANT ALL ON TABLES TO {app};
ALTER DEFAULT PRIVILEGES FOR ROLE {admin} GRANT ALL ON SEQUENCES TO {app};
ALTER DEFAULT PRIVILEGES FOR ROLE {admin} GRANT ALL ON TYPES TO {app};`)
}

// postgresRestoredSQL gives the app role what a restore made as the admin user: every
// schema but the system's, and every object in them the admin user owns, except
// extensions' own. REASSIGN OWNED can't move what the bootstrap superuser owns, so each
// object is moved by itself.
func postgresRestoredSQL(c Credentials) string {
	return postgresReplacer(c).Replace(`DO $$DECLARE
  app text := {app_lit};
  me oid := (SELECT oid FROM pg_roles WHERE rolname = current_user);
  stmt text;
BEGIN
  FOR stmt IN
    WITH ns AS (SELECT oid, nspname, nspowner FROM pg_namespace WHERE nspname !~ '^pg_' AND nspname <> 'information_schema'),
    ext AS (SELECT classid, objid FROM pg_depend WHERE deptype = 'e')
    SELECT format('ALTER SCHEMA %I OWNER TO %I', n.nspname, app) FROM ns n
      WHERE n.nspowner = me AND n.oid NOT IN (SELECT objid FROM ext WHERE classid = 'pg_namespace'::regclass)
    UNION ALL
    SELECT format('ALTER %s %I.%I OWNER TO %I', CASE c.relkind WHEN 'v' THEN 'VIEW' WHEN 'm' THEN 'MATERIALIZED VIEW'
        WHEN 'S' THEN 'SEQUENCE' WHEN 'f' THEN 'FOREIGN TABLE' ELSE 'TABLE' END, n.nspname, c.relname, app)
      FROM pg_class c JOIN ns n ON n.oid = c.relnamespace
      WHERE c.relowner = me AND c.relkind IN ('r', 'p', 'v', 'm', 'f', 'S')
        AND c.oid NOT IN (SELECT objid FROM ext WHERE classid = 'pg_class'::regclass)
        AND NOT EXISTS (SELECT FROM pg_depend d WHERE c.relkind = 'S' AND d.classid = 'pg_class'::regclass AND d.objid = c.oid
          AND d.refclassid = 'pg_class'::regclass AND d.deptype IN ('a', 'i')) -- a column's sequence moves with its table
    UNION ALL
    SELECT format('ALTER ROUTINE %s OWNER TO %I', p.oid::regprocedure, app) FROM pg_proc p JOIN ns n ON n.oid = p.pronamespace
      WHERE p.proowner = me AND p.oid NOT IN (SELECT objid FROM ext WHERE classid = 'pg_proc'::regclass)
    UNION ALL
    SELECT format('ALTER %s %I.%I OWNER TO %I', CASE t.typtype WHEN 'd' THEN 'DOMAIN' ELSE 'TYPE' END, n.nspname, t.typname, app)
      FROM pg_type t JOIN ns n ON n.oid = t.typnamespace
      WHERE t.typowner = me AND t.typtype IN ('b', 'c', 'd', 'e', 'r')
        AND (t.typtype <> 'c' OR (SELECT relkind FROM pg_class WHERE oid = t.typrelid) = 'c') -- a table's row type moves with it
        AND NOT EXISTS (SELECT FROM pg_type e WHERE e.typarray = t.oid) -- an array type moves with its element type
        AND t.oid NOT IN (SELECT objid FROM ext WHERE classid = 'pg_type'::regclass)
    UNION ALL
    SELECT format('ALTER COLLATION %I.%I OWNER TO %I', n.nspname, o.collname, app) FROM pg_collation o JOIN ns n ON n.oid = o.collnamespace
      WHERE o.collowner = me AND o.oid NOT IN (SELECT objid FROM ext WHERE classid = 'pg_collation'::regclass)
    UNION ALL
    SELECT format('ALTER CONVERSION %I.%I OWNER TO %I', n.nspname, o.conname, app) FROM pg_conversion o JOIN ns n ON n.oid = o.connamespace
      WHERE o.conowner = me AND o.oid NOT IN (SELECT objid FROM ext WHERE classid = 'pg_conversion'::regclass)
    UNION ALL
    SELECT format('ALTER OPERATOR %s OWNER TO %I', o.oid::regoperator, app) FROM pg_operator o JOIN ns n ON n.oid = o.oprnamespace
      WHERE o.oprowner = me AND o.oid NOT IN (SELECT objid FROM ext WHERE classid = 'pg_operator'::regclass)
    UNION ALL
    SELECT format('ALTER OPERATOR CLASS %I.%I USING %I OWNER TO %I', n.nspname, o.opcname, a.amname, app)
      FROM pg_opclass o JOIN ns n ON n.oid = o.opcnamespace JOIN pg_am a ON a.oid = o.opcmethod
      WHERE o.opcowner = me AND o.oid NOT IN (SELECT objid FROM ext WHERE classid = 'pg_opclass'::regclass)
    UNION ALL
    SELECT format('ALTER OPERATOR FAMILY %I.%I USING %I OWNER TO %I', n.nspname, o.opfname, a.amname, app)
      FROM pg_opfamily o JOIN ns n ON n.oid = o.opfnamespace JOIN pg_am a ON a.oid = o.opfmethod
      WHERE o.opfowner = me AND o.oid NOT IN (SELECT objid FROM ext WHERE classid = 'pg_opfamily'::regclass)
    UNION ALL
    SELECT format('ALTER TEXT SEARCH CONFIGURATION %I.%I OWNER TO %I', n.nspname, o.cfgname, app) FROM pg_ts_config o JOIN ns n ON n.oid = o.cfgnamespace
      WHERE o.cfgowner = me AND o.oid NOT IN (SELECT objid FROM ext WHERE classid = 'pg_ts_config'::regclass)
    UNION ALL
    SELECT format('ALTER TEXT SEARCH DICTIONARY %I.%I OWNER TO %I', n.nspname, o.dictname, app) FROM pg_ts_dict o JOIN ns n ON n.oid = o.dictnamespace
      WHERE o.dictowner = me AND o.oid NOT IN (SELECT objid FROM ext WHERE classid = 'pg_ts_dict'::regclass)
    UNION ALL
    SELECT format('ALTER STATISTICS %I.%I OWNER TO %I', n.nspname, o.stxname, app) FROM pg_statistic_ext o JOIN ns n ON n.oid = o.stxnamespace
      WHERE o.stxowner = me
    UNION ALL
    SELECT format('ALTER LARGE OBJECT %s OWNER TO %I', o.oid, app) FROM pg_largeobject_metadata o WHERE o.lomowner = me
  LOOP
    EXECUTE stmt;
  END LOOP;
END$$;`)
}

// postgresReplacer fills in a statement's {placeholders} from c, quoted.
func postgresReplacer(c Credentials) *strings.Replacer {
	return strings.NewReplacer(
		"{app}", quoteIdent(c.AppUser()), "{app_lit}", quoteLiteral(c.AppUser()),
		"{app_password}", quoteLiteral(c.AppPassword()),
		"{admin}", quoteIdent(c["user"]), "{database}", quoteIdent(c["database"]))
}

// quoteIdent quotes a Postgres identifier.
func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// quoteLiteral quotes a Postgres string literal (standard_conforming_strings is on).
func quoteLiteral(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
