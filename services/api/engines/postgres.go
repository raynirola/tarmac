package engines

import (
	"fmt"
	"strconv"
	"strings"
)

func init() { Register(postgres{}) }

type postgres struct{}

func (postgres) Type() string       { return "postgres" }
func (postgres) Category() string   { return "database" }
func (postgres) Name() string       { return "PostgreSQL" }
func (postgres) Versions() []string { return []string{"18", "17", "16"} }

func (postgres) NewCredentials(dbName string) Credentials {
	return Credentials{"user": "neo", "password": Password(), "database": strings.ReplaceAll(dbName, "-", "_")}
}

func (postgres) Container(version string, c Credentials) Container {
	return Container{
		Image: "postgres:" + version,
		Port:  5432,
		// The postgres 18+ images keep data in a versioned subdirectory of this path.
		DataDir: "/var/lib/postgresql",
		Env: map[string]string{
			"POSTGRES_USER":     c["user"],
			"POSTGRES_PASSWORD": c["password"],
			"POSTGRES_DB":       c["database"],
		},
	}
}

func (postgres) BuildHints() map[string]string {
	return map[string]string{"RAILPACK_PHP_EXTENSIONS": "pdo_pgsql,pgsql"}
}

// Backups are pg_dump's custom format: compressed, and restorable object by object.
func (postgres) BackupCommand(c Credentials) []string {
	return []string{"pg_dump", "-Fc", "-U", c["user"], "-d", c["database"]}
}

func (postgres) RestoreCommand(c Credentials) []string {
	return []string{"pg_restore", "--clean", "--if-exists", "--no-owner", "--single-transaction", "-U", c["user"], "-d", c["database"]}
}

func (postgres) BackupExtension() string { return "pgdump" }

func (postgres) ReadyCheck(c Credentials) []string {
	// Over TCP, so it fails while the init scripts' socket-only server is running.
	return []string{"pg_isready", "-h", "127.0.0.1", "-U", c["user"], "-d", c["database"]}
}

func (postgres) URL(c Credentials, host string, port int) string {
	return fmt.Sprintf("postgres://%s:%s@%s/%s", c["user"], c["password"], hostPort(host, port), c["database"])
}

func (p postgres) AppEnv(c Credentials, host string, port int) map[string]string {
	url := p.URL(c, host, port)
	return map[string]string{
		"DATABASE_URL": url,
		"PGHOST":       host,
		"PGPORT":       strconv.Itoa(port),
		"PGUSER":       c["user"],
		"PGPASSWORD":   c["password"],
		"PGDATABASE":   c["database"],
		// Laravel
		"DB_CONNECTION": "pgsql",
		"DB_URL":        url,
		"DB_HOST":       host,
		"DB_PORT":       strconv.Itoa(port),
		"DB_DATABASE":   c["database"],
		"DB_USERNAME":   c["user"],
		"DB_PASSWORD":   c["password"],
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

// A replica clones the primary with pg_basebackup on its first start (-R writes the
// standby configuration), then streams changes and serves reads as a hot standby.
const postgresReplicaScript = `set -e
export PGPASSWORD="$POSTGRES_PASSWORD"
if [ ! -s "$PGDATA/PG_VERSION" ]; then
  until pg_isready -q -h "$NEO_PRIMARY" -U "$POSTGRES_USER"; do sleep 1; done
  mkdir -p "$PGDATA" && chown postgres:postgres "$PGDATA" && chmod 700 "$PGDATA"
  gosu postgres pg_basebackup -h "$NEO_PRIMARY" -U "$POSTGRES_USER" -D "$PGDATA" -R -X stream
fi
exec gosu postgres postgres -c hot_standby=on`

func (p postgres) ReplicaContainer(version string, c Credentials, primaryHost string) Container {
	spec := p.Container(version, c)
	spec.Entrypoint = "/bin/sh"
	spec.Args = []string{"-c", postgresReplicaScript}
	spec.Env["NEO_PRIMARY"] = primaryHost
	return spec
}

func (postgres) ReplicaReadyCheck(c Credentials) []string {
	return []string{"sh", "-c", `[ "$(psql -U ` + c["user"] + ` -d ` + c["database"] + ` -tAc 'select pg_is_in_recovery()')" = t ]`}
}

func (p postgres) ReplicaEnv(c Credentials, host string, port int) map[string]string {
	url := p.URL(c, host, port)
	return map[string]string{
		"DATABASE_READ_URL": url, // load-balanced across replicas by private DNS
		"PGHOST_READ":       host,
		"DB_READ_HOST":      host, // Laravel: 'read' => ['host' => env('DB_READ_HOST')]
	}
}
