package engines

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// testArchive is an archive's settings with recognizable secrets.
var testArchive = map[string]string{"WALG_S3_PREFIX": "s3://b/pitr/own", "WALG_LIBSODIUM_KEY": "own-key",
	"AWS_ACCESS_KEY_ID": "OWN", "AWS_SECRET_ACCESS_KEY": "own-secret"}

// testSource is a restore's source archive, read with the restore's own account.
var testSource = map[string]string{"WALG_S3_PREFIX": "s3://b/pitr/src", "WALG_LIBSODIUM_KEY": "src-key",
	"AWS_ACCESS_KEY_ID": "RESTORE", "AWS_SECRET_ACCESS_KEY": "restore-secret"}

// secretsIn lists the archives' secrets found in the strings.
func secretsIn(ss ...string) []string {
	var found []string
	for _, s := range ss {
		for _, secret := range []string{"own-key", "own-secret", "src-key", "restore-secret"} {
			if strings.Contains(s, secret) {
				found = append(found, secret)
			}
		}
	}
	return found
}

// specStrings is everything a container spec says: what anything in or inspecting the
// container could read.
func specStrings(spec Container) []string {
	ss := append([]string{spec.Entrypoint}, spec.Args...)
	for k, v := range spec.Env {
		ss = append(ss, k+"="+v)
	}
	return ss
}

func TestArchivingKeepsTheArchiveOutOfTheServersEnvironment(t *testing.T) {
	p := postgres{}
	c := p.NewCredentials("db")
	spec := p.Container("18", c)
	p.Archive(&spec, c)
	if found := secretsIn(specStrings(spec)...); len(found) > 0 {
		t.Errorf("the archive's secrets are in the container's spec: %v", found)
	}
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "WALG_LIBSODIUM_KEY", "WALG_S3_PREFIX"} {
		if _, ok := spec.Env[k]; ok {
			t.Errorf("%s is in the server's environment", k)
		}
	}
	if !strings.Contains(strings.Join(spec.Args, " "), "archive_command=wal-g --config "+walgConfig+" wal-push %p") {
		t.Errorf("the archive command doesn't read the settings file: %q", spec.Args)
	}
	if !strings.Contains(spec.Args[1], "until [ -s "+walgConfig+" ]") || !strings.HasSuffix(spec.Args[1], `exec docker-entrypoint.sh "$@"`) {
		t.Errorf("the server doesn't wait for its settings before starting:\n%s", spec.Args[1])
	}
	for _, cmd := range [][]string{p.BaseBackup(), p.Retain(8)} {
		if !strings.Contains(strings.Join(cmd, " "), "--config "+walgConfig) {
			t.Errorf("%q doesn't read the settings file", cmd)
		}
	}
}

func TestArchiveSettingsReachOnlyTheArchiversFiles(t *testing.T) {
	cmd := postgres{}.ArchiveSettings(testArchive, testSource)
	env, argv, err := SplitExecEnvs(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if found := secretsIn(argv...); len(found) > 0 {
		t.Errorf("secrets in the command's arguments: %v", found)
	}
	got := map[string]map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		var settings map[string]string
		if err := json.Unmarshal([]byte(v), &settings); err != nil {
			t.Fatalf("%s isn't a WAL-G configuration: %v", k, err)
		}
		got[k] = settings
	}
	if got["TARMAC_ARCHIVE"]["AWS_SECRET_ACCESS_KEY"] != "own-secret" || got["TARMAC_ARCHIVE_SOURCE"]["AWS_SECRET_ACCESS_KEY"] != "restore-secret" {
		t.Errorf("settings: %v", got)
	}
	script := argv[len(argv)-1]
	for _, want := range []string{"umask 077", "chmod 700 " + walgSettingsDir, "chown postgres:postgres", "chmod 600", `mv -f "$1.new" "$1"`} {
		if !strings.Contains(script, want) {
			t.Errorf("the settings files aren't written privately (no %q):\n%s", want, script)
		}
	}
	if strings.Index(script, walgSourceConfig) > strings.LastIndex(script, walgConfig+` "$TARMAC_ARCHIVE"`) {
		t.Error("the source's settings must be in place before the archive's, which the server waits for")
	}
	if env, _, _ := SplitExecEnvs(postgres{}.ArchiveSettings(testArchive, nil)); len(env) != 1 {
		t.Errorf("a database that isn't recovering gets a source archive: %d settings", len(env))
	}
}

func TestRecoverKeepsTheSourceArchiveOutOfTheEnvironment(t *testing.T) {
	p := postgres{}
	c := p.NewCredentials("db")
	spec := p.Container("18", c)
	p.Archive(&spec, c)
	p.Recover(&spec, "base_1", time.Unix(0, 0))
	if found := secretsIn(specStrings(spec)...); len(found) > 0 {
		t.Errorf("secrets in the recovering container's spec: %v", found)
	}
	if spec.Env["TARMAC_FROM_BACKUP"] != "base_1" || spec.Args[1] != postgresRecoverScript {
		t.Errorf("not recovering: %v %q", spec.Env, spec.Args)
	}
	if strings.Count(strings.Join(spec.Args, " "), "archive_mode=on") != 1 {
		t.Errorf("not archiving once recovered: %q", spec.Args)
	}
}

func TestRecoverScriptKeepsKeysOutOfTheDataDirectory(t *testing.T) {
	// restore_command names the settings file: no key is written to postgresql.auto.conf.
	conf, _, ok := strings.Cut(postgresRecoverScript[strings.Index(postgresRecoverScript, "<<'CONF'"):], "\nCONF\n")
	if !ok {
		t.Fatal("no quoted heredoc for the recovery settings")
	}
	if !strings.Contains(conf, "restore_command = 'wal-g --config "+walgSourceConfig+" wal-fetch %f %p'") {
		t.Errorf("restore_command doesn't read the source's settings file:\n%s", conf)
	}
	if !strings.Contains(postgresRecoverScript, "gosu postgres wal-g --config "+walgSourceConfig+" backup-fetch") {
		t.Error("the base backup isn't fetched with the source's settings")
	}
	if !strings.Contains(postgresRecoverScript, "until [ -s "+walgSourceConfig+" ]") {
		t.Error("recovery doesn't wait for the source's settings")
	}
}

func TestPostgresAppsGetTheAppAccount(t *testing.T) {
	p := postgres{}
	c := p.NewCredentials("my-db")
	if c.AppUser() != "app" || c.AppPassword() == "" || c.AppPassword() == c["password"] || c["user"] == "app" {
		t.Fatalf("credentials: %v", c)
	}
	env := p.AppEnv(c, "db", 5432)
	maps := []map[string]string{env, p.PoolerEnv(c, "pool", 5432), p.ReplicaEnv(c, "rep", 5432)}
	for _, m := range maps {
		for k, v := range m {
			if strings.Contains(v, c["password"]) || v == c["user"] {
				t.Errorf("%s hands out the admin account: %s", k, v)
			}
		}
	}
	if env["DATABASE_URL"] != "postgres://app:"+c.AppPassword()+"@db:5432/my_db" || env["PGUSER"] != "app" || env["DB_PASSWORD"] != c.AppPassword() {
		t.Errorf("app env: %v", env)
	}
	pool := p.PoolerContainer(c, "db", 5432, map[string]string{"pool_mode": "transaction", "pool_size": "20"})
	if pool.Env["DB_USER"] != "app" || pool.Env["DB_PASSWORD"] != c.AppPassword() {
		t.Errorf("the pooler doesn't use the app account: %v", pool.Env)
	}
	if check := strings.Join(Redact(p.PoolerReadyCheck(c, "pool")), " "); !strings.Contains(check, "-U app") {
		t.Errorf("pooler check: %s", check)
	}
}

func TestPostgresAppAccountSQL(t *testing.T) {
	p := postgres{}
	c := p.NewCredentials("my-db")
	cmds := p.AppAccountCommands(c)
	if len(cmds) != 1 {
		t.Fatalf("commands: %q", cmds)
	}
	env, argv, err := SplitExecEnvs(cmds[0])
	if err != nil || len(env) != 1 {
		t.Fatalf("the SQL isn't passed through the environment: %q %v", env, err)
	}
	if strings.Contains(strings.Join(argv, " "), c.AppPassword()) {
		t.Error("the app password is in the command's arguments")
	}
	if argv[len(argv)-2] != "tarmac" || argv[len(argv)-1] != "my_db" {
		t.Errorf("not run as the admin user in the app's database: %q", argv)
	}
	sql := strings.TrimPrefix(env[0], "TARMAC_SQL=")
	for _, want := range []string{
		`IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'app') THEN CREATE ROLE "app"`,
		`ALTER ROLE "app" WITH LOGIN NOSUPERUSER NOCREATEROLE NOCREATEDB NOREPLICATION NOBYPASSRLS PASSWORD '` + c.AppPassword() + `'`,
		`ALTER DATABASE "my_db" OWNER TO "app"`,
		`ALTER DEFAULT PRIVILEGES FOR ROLE "tarmac" GRANT ALL ON TABLES TO "app"`,
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("missing %q in:\n%s", want, sql)
		}
	}
	if strings.Contains(sql, "ON FUNCTIONS") || strings.Contains(sql, "ON ROUTINES") || strings.Contains(sql, c["password"]) {
		t.Errorf("grants functions by default, or holds the admin password:\n%s", sql)
	}
}

func TestPostgresRestoreHandsTheDataToTheAppAccount(t *testing.T) {
	p := postgres{}
	c := p.NewCredentials("db")
	env, argv, err := SplitExecEnvs(p.RestoreCommand(c))
	if err != nil || len(env) != 1 {
		t.Fatalf("%q %v", env, err)
	}
	script := argv[2]
	if !strings.HasPrefix(script, "pg_restore --clean --if-exists --no-owner --single-transaction") || !strings.Contains(script, " && "+postgresRunSQL) {
		t.Errorf("restore: %s", script)
	}
	sql := strings.TrimPrefix(env[0], "TARMAC_SQL=")
	for _, want := range []string{"ALTER SCHEMA %I OWNER TO %I", "ALTER ROUTINE %s OWNER TO %I", "'MATERIALIZED VIEW'", "ALTER LARGE OBJECT",
		"deptype = 'e'", "d.deptype IN ('a', 'i')", "e.typarray = t.oid", `app text := 'app'`} {
		if !strings.Contains(sql, want) {
			t.Errorf("missing %q in the ownership SQL", want)
		}
	}
}

func TestQuoting(t *testing.T) {
	if quoteIdent(`a"b`) != `"a""b"` || quoteLiteral("it's") != `'it''s'` {
		t.Error("quoting")
	}
}
