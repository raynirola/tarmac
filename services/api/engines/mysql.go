package engines

import (
	"fmt"
	"strconv"
	"strings"
)

func init() { Register(mysql{}) }

type mysql struct{}

func (mysql) Type() string       { return "mysql" }
func (mysql) Category() string   { return "database" }
func (mysql) Name() string       { return "MySQL" }
func (mysql) Versions() []string { return []string{"8.4", "9"} }

func (mysql) NewCredentials(dbName string) Credentials {
	return Credentials{
		"user":          "tarmac",
		"password":      Password(),
		"root_password": Password(),
		"database":      strings.ReplaceAll(dbName, "-", "_"),
	}
}

func (mysql) Container(version string, c Credentials) Container {
	return Container{
		Image:   "mysql:" + version,
		Port:    3306,
		DataDir: "/var/lib/mysql",
		Env: map[string]string{
			"MYSQL_ROOT_PASSWORD": c["root_password"],
			"MYSQL_DATABASE":      c["database"],
			"MYSQL_USER":          c["user"],
			"MYSQL_PASSWORD":      c["password"],
		},
	}
}

func (mysql) BuildHints() map[string]string {
	return map[string]string{"RAILPACK_PHP_EXTENSIONS": "pdo_mysql,mysqli"}
}

// The root password comes from the container's environment, so it isn't in the command line.
func (mysql) BackupCommand(c Credentials) []string {
	return []string{"sh", "-c", `exec mysqldump --single-transaction --routines --triggers -u root -p"$MYSQL_ROOT_PASSWORD" ` + c["database"]}
}

func (mysql) RestoreCommand(c Credentials) []string {
	return []string{"sh", "-c", `exec mysql -u root -p"$MYSQL_ROOT_PASSWORD" ` + c["database"]}
}

func (mysql) BackupExtension() string { return "sql" }

func (mysql) ReadyCheck(c Credentials) []string {
	// Over TCP: the image's temporary init server runs with networking off.
	return []string{"mysqladmin", "ping", "-h", "127.0.0.1", "-u", c["user"], "-p" + c["password"], "--silent"}
}

func (mysql) URL(c Credentials, host string, port int) string {
	return fmt.Sprintf("mysql://%s:%s@%s/%s", c["user"], c["password"], hostPort(host, port), c["database"])
}

func (m mysql) AppEnv(c Credentials, host string, port int) map[string]string {
	url := m.URL(c, host, port)
	return map[string]string{
		"DATABASE_URL": url,
		"MYSQL_URL":    url,
		// Laravel
		"DB_CONNECTION": "mysql",
		"DB_URL":        url,
		"DB_HOST":       host,
		"DB_PORT":       strconv.Itoa(port),
		"DB_DATABASE":   c["database"],
		"DB_USERNAME":   c["user"],
		"DB_PASSWORD":   c["password"],
	}
}
