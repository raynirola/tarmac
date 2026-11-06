package engines

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

func init() { Register(mongodb{}) }

type mongodb struct{}

func (mongodb) Type() string       { return "mongodb" }
func (mongodb) Category() string   { return "database" }
func (mongodb) Name() string       { return "MongoDB" }
func (mongodb) Versions() []string { return []string{"8", "7"} }

// The user is MongoDB's root user, created in the admin database on first start; apps
// connect to their own database with authSource=admin.
func (mongodb) NewCredentials(dbName string) Credentials {
	return Credentials{
		"user":     "tarmac",
		"password": Password(),
		"database": strings.ReplaceAll(dbName, "-", "_"),
	}
}

func (mongodb) Container(version string, c Credentials) Container {
	return Container{
		Image:   "mongo:" + version,
		Port:    27017,
		DataDir: "/data/db",
		Env: map[string]string{
			"MONGO_INITDB_ROOT_USERNAME": c["user"],
			"MONGO_INITDB_ROOT_PASSWORD": c["password"],
			"MONGO_INITDB_DATABASE":      c["database"],
		},
	}
}

// MongoSetPassword is the command that gives the root user a new password, live. Old
// and new both come in through the environment, so neither is in any process's
// arguments.
func MongoSetPassword(c Credentials, password string) []string {
	return append([]string{ExecEnv("TARMAC_MONGO_NEW_PASSWORD", password)},
		mongosh(c, fmt.Sprintf("db.getSiblingDB('admin').changeUserPassword(%q, process.env.TARMAC_MONGO_NEW_PASSWORD)", c["user"]))...)
}

// mongosh runs a script as the root user. The password comes in through the
// environment and the script logs in with it, so it's in no process's arguments.
func mongosh(c Credentials, script string) []string {
	return []string{ExecEnv("TARMAC_MONGO_PASSWORD", c["password"]), "mongosh", "--quiet", "--eval",
		fmt.Sprintf("db.getSiblingDB('admin').auth(%q, process.env.TARMAC_MONGO_PASSWORD); %s", c["user"], script)}
}

// mongoTool runs mongodump or mongorestore with the password in a config file written
// from the environment (by the shell's printf, a builtin), not in its arguments.
func mongoTool(c Credentials, tool string, args string) []string {
	return []string{ExecEnv("TARMAC_MONGO_PASSWORD", c["password"]), "sh", "-c", `set -e
umask 077
conf=$(mktemp)
trap 'rm -f "$conf"' EXIT
printf 'password: %s\n' "$TARMAC_MONGO_PASSWORD" > "$conf"
` + tool + ` --config "$conf" --username ` + c["user"] + ` --authenticationDatabase admin ` + args}
}

// ReadyCheck waits for the real server: on first start the image runs a temporary one,
// bound to 127.0.0.1, to create the user, then restarts it bound to every address.
func (mongodb) ReadyCheck(c Credentials) []string {
	// --bind_ip_all parses as net.bindIp "*" (net.bindIpAll on older servers).
	return mongosh(c, "const n = db.adminCommand({ getCmdLineOpts: 1 }).parsed.net || {}; quit(n.bindIpAll || n.bindIp === '*' || n.bindIp === '0.0.0.0' ? 0 : 1)")
}

func (mongodb) URL(c Credentials, host string, port int) string {
	return fmt.Sprintf("mongodb://%s:%s@%s/%s?authSource=admin",
		url.PathEscape(c["user"]), url.PathEscape(c["password"]), hostPort(host, port), c["database"])
}

func (m mongodb) AppEnv(c Credentials, host string, port int) map[string]string {
	u := m.URL(c, host, port)
	return map[string]string{
		"MONGODB_URL":      u,
		"MONGODB_URI":      u, // Laravel's mongodb package, Mongoose docs
		"MONGO_URL":        u,
		"MONGO_HOST":       host,
		"MONGO_PORT":       strconv.Itoa(port),
		"MONGO_USER":       c["user"],
		"MONGO_PASSWORD":   c["password"],
		"MONGO_DATABASE":   c["database"],
		"MONGODB_DATABASE": c["database"],
	}
}

// PHP apps need the mongodb extension for the driver.
func (mongodb) BuildHints() map[string]string {
	return map[string]string{"RAILPACK_PHP_EXTENSIONS": "mongodb"}
}

// Backups are mongodump archives, gzipped: every database on the server. Restoring drops
// each collection before loading it, so the data matches the backup.
func (mongodb) BackupCommand(c Credentials) []string {
	return mongoTool(c, "mongodump", "--quiet --archive --gzip")
}

func (mongodb) RestoreCommand(c Credentials) []string {
	return mongoTool(c, "mongorestore", "--quiet --archive --gzip --drop")
}

func (mongodb) BackupExtension() string { return "archive.gz" }

// The data files of a newer major version read an older one's after its
// featureCompatibilityVersion is set; that's a manual step, so no in-place upgrades.
