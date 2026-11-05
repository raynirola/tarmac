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

// Settings are applied with SET PERSIST: live, and kept in the data directory
// (mysqld-auto.cnf) across restarts. Sizes are given like 256M and set in bytes.
func (mysql) Settings() []Setting {
	size := `^[0-9]+(M|G)$`
	return []Setting{
		{Key: "max_connections", Default: "151", Pattern: `^[1-9][0-9]{0,4}$`, Description: "Most client connections at once"},
		{Key: "innodb_buffer_pool_size", Default: "128M", Pattern: size, Description: "Memory for caching tables and indexes (resized live)"},
		{Key: "slow_query_log", Default: "off", Choices: []string{"off", "on"}, Description: "Log statements slower than long_query_time"},
		{Key: "long_query_time", Default: "10", Pattern: `^[0-9]+(\.[0-9]+)?$`, Description: "What counts as slow, in seconds"},
		{Key: "wait_timeout", Default: "28800", Pattern: `^[1-9][0-9]*$`, Description: "Close idle connections after this many seconds"},
		{Key: "max_allowed_packet", Default: "64M", Pattern: size, Description: "Largest query or row"},
	}
}

func (mysql) Configure(*Container, Credentials, map[string]string) {}

func (mysql) ApplyCommands(c Credentials, s map[string]string) [][]string {
	var stmts []string
	for _, st := range (mysql{}).Settings() {
		v := s[st.Key]
		switch {
		case strings.HasSuffix(v, "M") || strings.HasSuffix(v, "G"):
			n, _ := strconv.ParseInt(v[:len(v)-1], 10, 64)
			if strings.HasSuffix(v, "G") {
				n <<= 10
			}
			v = strconv.FormatInt(n<<20, 10)
		case v == "on" || v == "off":
			v = strings.ToUpper(v)
		}
		stmts = append(stmts, fmt.Sprintf("SET PERSIST %s = %s", st.Key, v)) // values match a Pattern or Choices
	}
	return [][]string{MySQLAsRoot(strings.Join(stmts, "; "))}
}

// MySQLAsRoot runs SQL as root inside the container. The SQL (which may set a password)
// comes in through the environment and reaches mysql on stdin, and the root password
// through MYSQL_PWD, so neither is in any process's arguments.
func MySQLAsRoot(sql string) []string {
	return []string{ExecEnv("TARMAC_SQL", sql), "sh", "-c", `printf '%s' "$TARMAC_SQL" | MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql -N -B --raw -u root`}
}

// UpgradesInPlace: MySQL upgrades an older version's data directory when it starts.
func (mysql) UpgradesInPlace() bool { return true }

func (mysql) BuildHints() map[string]string {
	return map[string]string{"RAILPACK_PHP_EXTENSIONS": "pdo_mysql,mysqli"}
}

// The root password reaches the client as MYSQL_PWD, from the container's environment,
// so it isn't in any process's arguments.
func (mysql) BackupCommand(c Credentials) []string {
	return []string{"sh", "-c", `MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysqldump --single-transaction --routines --triggers -u root ` + c["database"]}
}

func (mysql) RestoreCommand(c Credentials) []string {
	return []string{"sh", "-c", `MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql -u root ` + c["database"]}
}

func (mysql) BackupExtension() string { return "sql" }

func (mysql) ReadyCheck(c Credentials) []string {
	// Over TCP: the image's temporary init server runs with networking off.
	return []string{ExecEnv("MYSQL_PWD", c["password"]), "mysqladmin", "ping", "-h", "127.0.0.1", "-u", c["user"], "--silent"}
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
