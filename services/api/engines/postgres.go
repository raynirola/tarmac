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
