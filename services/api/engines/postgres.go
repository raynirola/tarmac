// PostgreSQL (with pgvector): settings, read replicas, PgBouncer pooling, pg_dump backups,
// and point-in-time restore with WAL-G.

package engines

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// init registers PostgreSQL.
func init() { Register(postgres{}) }

// postgres is PostgreSQL. Its major upgrades copy the data into a server of the new
// version (the platform's upgradeMajor), so it isn't an InPlaceUpgrader.
type postgres struct{}

// Type is "postgres".
func (postgres) Type() string { return "postgres" }

// Category is "database".
func (postgres) Category() string { return "database" }

// Name is "PostgreSQL".
func (postgres) Name() string { return "PostgreSQL" }

// Versions are the supported major versions, default first.
func (postgres) Versions() []string { return []string{"18", "17", "16"} }

// NewCredentials makes the admin user (the platform's) and the app account, and names
// the database after the service (with _ for -).
func (p postgres) NewCredentials(dbName string) Credentials {
	return Credentials{"user": "tarmac", "password": Password(), "database": strings.ReplaceAll(dbName, "-", "_"),
		AppUserKey: p.AppUser(), AppPasswordKey: Password()}
}

// Container runs the image of version, which creates the admin user (a superuser) and
// the database on its first start; AppAccountCommands then hands the database to the
// app account.
func (postgres) Container(version string, c Credentials) Container {
	return Container{
		Image:   postgresImage(version),
		Port:    5432,
		DataDir: postgresDataDir(version),
		Env: map[string]string{
			"POSTGRES_USER":     c["user"],
			"POSTGRES_PASSWORD": c["password"],
			"POSTGRES_DB":       c["database"],
		},
	}
}

// Settings are applied with ALTER SYSTEM, which keeps them in the data directory, and a
// reload; the few that need a restart (marked) get one (Restarter).
func (postgres) Settings() []Setting {
	size, duration := `^[0-9]+(kB|MB|GB)$`, `^[0-9]+(ms|s|min|h)?$`
	return []Setting{
		{Key: "max_connections", Default: "100", Pattern: `^[1-9][0-9]{0,4}$`, Description: "Most client connections at once (restarts the database)"},
		{Key: "shared_buffers", Default: "128MB", Pattern: size, Description: "Memory for caching table and index pages (restarts the database)"},
		{Key: "work_mem", Default: "4MB", Pattern: size, Description: "Memory for each sort or hash in a query, before it spills to disk"},
		{Key: "maintenance_work_mem", Default: "64MB", Pattern: size, Description: "Memory for VACUUM, CREATE INDEX and similar"},
		{Key: "effective_cache_size", Default: "4GB", Pattern: size, Description: "The planner's estimate of memory available for caching"},
		{Key: "statement_timeout", Default: "0", Pattern: duration, Description: "Cancel statements that run longer; 0 for no limit"},
		{Key: "idle_in_transaction_session_timeout", Default: "0", Pattern: duration, Description: "End sessions left idle inside a transaction; 0 for never"},
		{Key: "log_min_duration_statement", Default: "-1", Pattern: `^(-1|[0-9]+(ms|s|min)?)$`, Description: "Log statements slower than this; -1 for none"},
		{Key: "query_stats", Default: "off", Choices: []string{"off", "on"}, Description: "Track query performance with pg_stat_statements (restarts the database)"},
		{Key: "pooling", Default: "off", Choices: []string{"off", "on"}, Description: "Run PgBouncer at <name>-pooler; linked services get DATABASE_POOL_URL"},
		{Key: "pool_mode", Default: "transaction", Choices: []string{"transaction", "session"}, Description: "transaction: a server connection per transaction (most sharing); session: per client connection"},
		{Key: "pool_size", Default: "20", Pattern: `^[1-9][0-9]{0,3}$`, Description: "Server connections the pooler keeps open (keep under max_connections)"},
	}
}

// Configure does nothing: ApplyCommands sets everything on the running server.
func (postgres) Configure(*Container, Credentials, map[string]string) {}

// ApplyCommands sets the server's settings with ALTER SYSTEM (not the pooler's), loads or
// unloads pg_stat_statements for query_stats, and reloads the configuration.
func (postgres) ApplyCommands(c Credentials, s map[string]string) [][]string {
	sql := func(stmt string) []string {
		return []string{"psql", "-U", c["user"], "-d", c["database"], "-XAtq", "-v", "ON_ERROR_STOP=1", "-c", stmt}
	}
	var cmds [][]string
	for _, st := range (postgres{}).Settings() {
		if st.Key == "query_stats" || poolerSettings[st.Key] {
			continue
		}
		cmds = append(cmds, sql(fmt.Sprintf("ALTER SYSTEM SET %s = '%s'", st.Key, s[st.Key]))) // values match a Pattern: no quotes
	}
	if s["query_stats"] == "on" {
		cmds = append(cmds, sql("ALTER SYSTEM SET shared_preload_libraries = 'pg_stat_statements'"))
	} else {
		cmds = append(cmds, sql("ALTER SYSTEM RESET shared_preload_libraries"))
	}
	cmds = append(cmds, sql("SELECT pg_reload_conf()"))
	if s["query_stats"] == "on" {
		cmds = append(cmds, sql("CREATE EXTENSION IF NOT EXISTS pg_stat_statements"))
	}
	return cmds
}

// poolerSettings configure PgBouncer, not Postgres.
var poolerSettings = map[string]bool{"pooling": true, "pool_mode": true, "pool_size": true}

// pgbouncerImage is the PgBouncer image the pooler runs.
const pgbouncerImage = "edoburu/pgbouncer:v1.25.2-p0"

// PoolerContainer runs PgBouncer in front of the server at primaryHost:port, with the
// pool settings, for the app account: clients sign in with its password, and the pooler
// reaches the server as it.
func (postgres) PoolerContainer(c Credentials, primaryHost string, port int, s map[string]string) Container {
	return Container{
		Image: pgbouncerImage,
		Port:  5432,
		Env: map[string]string{
			"DB_HOST": primaryHost, "DB_PORT": strconv.Itoa(port), "DB_USER": c.AppUser(), "DB_PASSWORD": c.AppPassword(), "DB_NAME": c["database"],
			"AUTH_TYPE": "scram-sha-256", "POOL_MODE": s["pool_mode"], "DEFAULT_POOL_SIZE": s["pool_size"],
			"MAX_CLIENT_CONN": "1000", "MAX_PREPARED_STATEMENTS": "200", // prepared statements work in transaction mode too
			"IGNORE_STARTUP_PARAMETERS": "extra_float_digits,options", "LISTEN_PORT": "5432",
		},
	}
}

// PoolerEnv gives apps DATABASE_POOL_URL and the pooler's host and port.
func (p postgres) PoolerEnv(c Credentials, host string, port int) map[string]string {
	return map[string]string{
		"DATABASE_POOL_URL": p.URL(c, host, port),
		"PGHOST_POOL":       host,
		"DB_POOL_HOST":      host, // Laravel: point DB_HOST at it to pool every query
		"DB_POOL_PORT":      strconv.Itoa(port),
	}
}

// PoolerReadyCheck queries the database through the pooler with psql, as the app
// account, its password in psql's environment.
func (postgres) PoolerReadyCheck(c Credentials, poolerHost string) []string {
	return []string{ExecEnv("PGPASSWORD", c.AppPassword()), "psql", "-h", poolerHost, "-U", c.AppUser(), "-d", c["database"], "-XAtc", "select 1"}
}

// PendingRestart prints "t" while a changed setting waits for a restart.
func (postgres) PendingRestart(c Credentials) []string {
	return []string{"psql", "-U", c["user"], "-d", c["database"], "-XAtc", "SELECT count(*) > 0 FROM pg_settings WHERE pending_restart"}
}

// postgresImage is the official Postgres image with pgvector added (pgvector/pgvector),
// so the vector extension is there to install like the contrib ones.
func postgresImage(version string) string { return "pgvector/pgvector:pg" + version }

// postgresDataDir is the directory a version's image declares as its volume: the 18+
// images keep data in a versioned subdirectory of /var/lib/postgresql; older ones in
// /var/lib/postgresql/data. Mounting anywhere else would leave the data in an anonymous
// volume, lost when the container is recreated.
func postgresDataDir(version string) string {
	if v, _ := strconv.Atoi(version); v > 0 && v < 18 {
		return "/var/lib/postgresql/data"
	}
	return "/var/lib/postgresql"
}

// BuildHints add PHP's Postgres extensions.
func (postgres) BuildHints() map[string]string {
	return map[string]string{"RAILPACK_PHP_EXTENSIONS": "pdo_pgsql,pgsql"}
}

// BackupCommand dumps the app's database in pg_dump's custom format: compressed, and
// restorable object by object.
func (postgres) BackupCommand(c Credentials) []string {
	return []string{"pg_dump", "-Fc", "-U", c["user"], "-d", c["database"]}
}

// RestoreCommand replaces the database's objects with a BackupCommand dump's, in one
// transaction, as the admin user, then gives what it restored to the app account
// (postgresRestoredSQL).
func (postgres) RestoreCommand(c Credentials) []string {
	restore := `pg_restore --clean --if-exists --no-owner --single-transaction -U "$1" -d "$2"`
	return []string{ExecEnv("TARMAC_SQL", postgresRestoredSQL(c)), "sh", "-c", restore + " && " + postgresRunSQL, "sh", c["user"], c["database"]}
}

// BackupExtension is "pgdump".
func (postgres) BackupExtension() string { return "pgdump" }

// ReadyCheck asks pg_isready over TCP.
func (postgres) ReadyCheck(c Credentials) []string {
	// Over TCP, so it fails while the init scripts' socket-only server is running.
	return []string{"pg_isready", "-h", "127.0.0.1", "-U", c["user"], "-d", c["database"]}
}

// URL is a postgres:// URL for the app account and database.
func (postgres) URL(c Credentials, host string, port int) string {
	return fmt.Sprintf("postgres://%s:%s@%s/%s", c.AppUser(), c.AppPassword(), hostPort(host, port), c["database"])
}

// AppEnv gives apps DATABASE_URL, libpq's PG* variables, and Laravel's DB_* ones.
func (p postgres) AppEnv(c Credentials, host string, port int) map[string]string {
	url := p.URL(c, host, port)
	return map[string]string{
		"DATABASE_URL": url,
		"PGHOST":       host,
		"PGPORT":       strconv.Itoa(port),
		"PGUSER":       c.AppUser(),
		"PGPASSWORD":   c.AppPassword(),
		"PGDATABASE":   c["database"],
		// Laravel
		"DB_CONNECTION": "pgsql",
		"DB_URL":        url,
		"DB_HOST":       host,
		"DB_PORT":       strconv.Itoa(port),
		"DB_DATABASE":   c["database"],
		"DB_USERNAME":   c.AppUser(),
		"DB_PASSWORD":   c.AppPassword(),
	}
}

// ReplicationSetup lets replicas on the private network connect for streaming
// replication (wal_level=replica and max_wal_senders are already Postgres's defaults).
func (postgres) ReplicationSetup(c Credentials) [][]string {
	hba := `grep -q '^host replication all all' "$PGDATA/pg_hba.conf" || echo 'host replication all all scram-sha-256' >> "$PGDATA/pg_hba.conf"`
	return [][]string{
		{"sh", "-c", hba},
		{"psql", "-U", c["user"], "-d", c["database"], "-tAc", "select pg_reload_conf()"},
	}
}

// postgresReplicaScript starts a replica. It clones the primary with pg_basebackup on its first start (-R writes the
// standby configuration), then streams changes and serves reads as a hot standby.
const postgresReplicaScript = `set -e
export PGPASSWORD="$POSTGRES_PASSWORD"
if [ ! -s "$PGDATA/PG_VERSION" ]; then
  until pg_isready -q -h "$TARMAC_PRIMARY" -U "$POSTGRES_USER"; do sleep 1; done
  mkdir -p "$PGDATA" && chown postgres:postgres "$PGDATA" && chmod 700 "$PGDATA"
  gosu postgres pg_basebackup -h "$TARMAC_PRIMARY" -U "$POSTGRES_USER" -D "$PGDATA" -R -X stream
fi
exec gosu postgres postgres -c hot_standby=on`

// ReplicaContainer runs postgresReplicaScript on the primary's image.
func (p postgres) ReplicaContainer(version string, c Credentials, primaryHost string) Container {
	spec := p.Container(version, c)
	spec.Entrypoint = "/bin/sh"
	spec.Args = []string{"-c", postgresReplicaScript}
	spec.Env["TARMAC_PRIMARY"] = primaryHost
	return spec
}

// ReplicaReadyCheck succeeds once the replica is in recovery: a streaming hot standby.
func (postgres) ReplicaReadyCheck(c Credentials) []string {
	return []string{"sh", "-c", `[ "$(psql -U ` + c["user"] + ` -d ` + c["database"] + ` -tAc 'select pg_is_in_recovery()')" = t ]`}
}

// ReplicaEnv gives apps DATABASE_READ_URL and the replicas' host.
func (p postgres) ReplicaEnv(c Credentials, host string, port int) map[string]string {
	url := p.URL(c, host, port)
	return map[string]string{
		"DATABASE_READ_URL": url, // load-balanced across replicas by private DNS
		"PGHOST_READ":       host,
		"DB_READ_HOST":      host, // Laravel: 'read' => ['host' => env('DB_READ_HOST')]
	}
}

// --- point-in-time restore, with WAL-G (https://github.com/wal-g/wal-g)

// The WAL-G release the archiver image installs, and its checksums.
const (
	walgVersion = "v3.0.9"
	// sha256 of wal-g-pg-24.04-<arch>.tar.gz, from the release's .sha256 files
	walgSHA256Arm64 = "cb37c5f8391bd8ef2efceeb9c6995059c0abf2fa74b9b717b42a16a7c93cfde1"
	walgSHA256Amd64 = "444ce216230c254edef803e098a59a1746806da3e0d55671d7b0f0082db14ef4"
)

// ArchiverImage is the image of version with WAL-G added, checked against its release's
// checksum.
func (postgres) ArchiverImage(version string) (string, string) {
	return "tarmac/postgres-walg:" + version + "-" + walgVersion, `FROM ` + postgresImage(version) + `
ARG TARGETARCH
RUN set -eu; \
  case "$TARGETARCH" in \
    arm64) arch=aarch64; sum=` + walgSHA256Arm64 + ` ;; \
    amd64) arch=amd64; sum=` + walgSHA256Amd64 + ` ;; \
    *) echo "point-in-time restore isn't available for this database" >&2; exit 1 ;; \
  esac; \
  apt-get update; apt-get install -y --no-install-recommends ca-certificates curl; \
  curl -fsSL -o /tmp/walg.tar.gz "https://github.com/wal-g/wal-g/releases/download/` + walgVersion + `/wal-g-pg-24.04-$arch.tar.gz"; \
  echo "$sum  /tmp/walg.tar.gz" | sha256sum -c -; \
  tar -xzf /tmp/walg.tar.gz -C /tmp; \
  install -m 0755 "/tmp/wal-g-pg-24.04-$arch" /usr/local/bin/wal-g; \
  rm -rf /tmp/walg.tar.gz "/tmp/wal-g-pg-24.04-$arch"; \
  apt-get purge -y curl; apt-get autoremove -y; rm -rf /var/lib/apt/lists/*; \
  wal-g --version
`
}

// The archive's settings (where it is, its key, the account that reaches it) are in
// files only the archiver's user (postgres) reads, which ArchiveSettings writes once the
// container is up, never in its environment: the server's processes don't carry them,
// only WAL-G's, which reads them with --config.
const (
	walgSettingsDir  = "/etc/tarmac"
	walgConfig       = walgSettingsDir + "/walg.json"        // the database's own archive
	walgSourceConfig = walgSettingsDir + "/walg-source.json" // a restore's source archive, during recovery
	walg             = "wal-g --config " + walgConfig
	sourceWalg       = "wal-g --config " + walgSourceConfig
)

// archiveArgs start Postgres archiving its log with WAL-G. archive_timeout bounds how much
// can be lost: at most a minute of changes.
var archiveArgs = []string{"postgres", "-c", "archive_mode=on", "-c", "archive_command=" + walg + " wal-push %p", "-c", "archive_timeout=60"}

// awaitArchiveSettings waits for ArchiveSettings' files before the server starts.
const awaitArchiveSettings = `until [ -s ` + walgConfig + ` ]; do sleep 0.2; done
`

// postgresArchiveScript starts an archiving server, once its archive settings are there.
const postgresArchiveScript = `set -e
` + awaitArchiveSettings + `exec docker-entrypoint.sh "$@"`

// Archive starts Postgres with archiveArgs, through postgresArchiveScript.
func (postgres) Archive(spec *Container, c Credentials) {
	// For wal-g backup-push, which connects over the local socket.
	spec.Env["PGHOST"], spec.Env["PGUSER"], spec.Env["PGDATABASE"] = "/var/run/postgresql", c["user"], c["database"]
	spec.Entrypoint = "/bin/sh"
	spec.Args = append([]string{"-c", postgresArchiveScript, "archive"}, archiveArgs...)
}

// writeArchiveSettings writes the settings from the environment: the directory and files
// are postgres's alone (0700, 0600), each file is written whole and then moved into place.
const writeArchiveSettings = `set -e
umask 077
mkdir -p ` + walgSettingsDir + `
chown postgres:postgres ` + walgSettingsDir + ` && chmod 700 ` + walgSettingsDir + `
put() { printf '%s' "$2" > "$1.new" && chown postgres:postgres "$1.new" && chmod 600 "$1.new" && mv -f "$1.new" "$1"; }
if [ -n "$TARMAC_ARCHIVE_SOURCE" ]; then put ` + walgSourceConfig + ` "$TARMAC_ARCHIVE_SOURCE"; fi
put ` + walgConfig + ` "$TARMAC_ARCHIVE"`

// ArchiveSettings writes WAL-G's configuration files: archive's, and from's while
// recovering (nil otherwise). The settings come in through the command's environment.
func (postgres) ArchiveSettings(archive, from map[string]string) []string {
	cmd := []string{ExecEnv("TARMAC_ARCHIVE", walgJSON(archive))}
	if from != nil {
		cmd = append(cmd, ExecEnv("TARMAC_ARCHIVE_SOURCE", walgJSON(from)))
	}
	return append(cmd, "sh", "-c", writeArchiveSettings)
}

// walgJSON is settings as a WAL-G configuration file: the same keys as its environment
// variables.
func walgJSON(settings map[string]string) string {
	b, _ := json.Marshal(settings) // a map of strings always encodes
	return string(b)
}

// BaseBackup pushes a base backup of the data directory with WAL-G.
func (postgres) BaseBackup() []string {
	return []string{"sh", "-c", `exec ` + walg + ` backup-push "$PGDATA"`}
}

// ArchiverUser is "postgres", which owns the data directory.
func (postgres) ArchiverUser() string { return "postgres" }

// Retain keeps the newest keep full base backups with WAL-G.
func (postgres) Retain(keep int) []string {
	return []string{"wal-g", "--config", walgConfig, "delete", "retain", "FULL", strconv.Itoa(keep), "--confirm"}
}

// ListBackups lists WAL-G's base backups in detail, as JSON.
func (postgres) ListBackups() []string { return []string{"wal-g", "backup-list", "--json", "--detail"} }

// DeleteArchive deletes everything in the WAL-G archive.
func (postgres) DeleteArchive() []string {
	return []string{"wal-g", "delete", "everything", "FORCE", "--confirm"}
}

// SwitchLog runs pg_switch_wal, which closes the current segment so it's archived.
func (postgres) SwitchLog(c Credentials) []string {
	return []string{"psql", "-U", c["user"], "-d", c["database"], "-qtAc", "select pg_switch_wal()"}
}

// ArchiverStatus reads pg_stat_archiver, with the last archived time in RFC 3339.
func (postgres) ArchiverStatus(c Credentials) []string {
	return []string{"psql", "-U", c["user"], "-d", c["database"], "-tAc",
		`select archived_count, failed_count, coalesce(to_char(last_archived_time at time zone 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), '-') from pg_stat_archiver`}
}

// postgresRecoverScript is the recovering container's first start: once the archive
// settings are there (the source archive's, with the restore's read-only account on it,
// in walgSourceConfig), fetch the base backup into the empty data directory, then let
// Postgres replay the log from the source archive up to the target and promote. The
// restore_command names the settings file, so no key is in the data directory.
const postgresRecoverScript = `set -e
` + awaitArchiveSettings + `until [ -s ` + walgSourceConfig + ` ]; do sleep 0.2; done
if [ ! -s "$PGDATA/PG_VERSION" ]; then
  mkdir -p "$PGDATA" && chown postgres:postgres "$PGDATA" && chmod 700 "$PGDATA"
  gosu postgres ` + sourceWalg + ` backup-fetch "$PGDATA" "$TARMAC_FROM_BACKUP"
  gosu postgres touch "$PGDATA/recovery.signal"
  cat >> "$PGDATA/postgresql.auto.conf" <<'CONF'
restore_command = '` + sourceWalg + ` wal-fetch %f %p'
recovery_target_action = 'promote'
CONF
  echo "recovery_target_time = '$TARMAC_TARGET_TIME'" >> "$PGDATA/postgresql.auto.conf"
fi
exec docker-entrypoint.sh "$@"`

// Recover passes the base backup and the target to postgresRecoverScript, which runs
// before the image's own entrypoint, in place of postgresArchiveScript. The source
// archive's settings reach it through ArchiveSettings.
func (postgres) Recover(spec *Container, backup string, target time.Time) {
	spec.Env["TARMAC_FROM_BACKUP"], spec.Env["TARMAC_TARGET_TIME"] = backup, target.UTC().Format("2006-01-02 15:04:05.999999-07")
	spec.Entrypoint = "/bin/sh"
	spec.Args = append([]string{"-c", postgresRecoverScript, "recover"}, archiveArgs...)
}

// Recovered succeeds once the server is out of recovery.
func (postgres) Recovered(c Credentials) []string {
	return []string{"sh", "-c", `[ "$(psql -U ` + c["user"] + ` -d ` + c["database"] + ` -tAc 'select pg_is_in_recovery()')" = f ]`}
}

// FinishRecovery drops the recovery settings (ALTER SYSTEM can't share a transaction, so
// each runs on its own).
func (postgres) FinishRecovery(c Credentials) [][]string {
	var cmds [][]string
	for _, sql := range []string{"alter system reset restore_command", "alter system reset recovery_target_time",
		"alter system reset recovery_target_action", "select pg_reload_conf()"} {
		cmds = append(cmds, []string{"psql", "-U", c["user"], "-d", c["database"], "-qtAc", sql})
	}
	return cmds
}
