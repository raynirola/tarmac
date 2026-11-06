// MongoDB, run as its root user, with mongodump backups and live password changes.

package engines

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// init registers MongoDB.
func init() { Register(mongodb{}) }

// mongodb is MongoDB. The data files of a newer major version read an older one's only
// after its featureCompatibilityVersion is set, a manual step, so it doesn't upgrade in
// place (no InPlaceUpgrader).
type mongodb struct{}

// Type is "mongodb".
func (mongodb) Type() string { return "mongodb" }

// Category is "database".
func (mongodb) Category() string { return "database" }

// Name is "MongoDB".
func (mongodb) Name() string { return "MongoDB" }

// Versions are the supported major versions, default first.
func (mongodb) Versions() []string { return []string{"8", "7"} }

// NewCredentials makes MongoDB's root user, created in the admin database on first
// start; apps connect to their own database with authSource=admin.
func (mongodb) NewCredentials(dbName string) Credentials {
	return Credentials{
		"user":     "tarmac",
		"password": Password(),
		"database": strings.ReplaceAll(dbName, "-", "_"),
	}
}

// Container runs the official image, which creates the root user and database on its
// first start.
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

// URL is a mongodb:// URL for the app's database, authenticated against admin.
func (mongodb) URL(c Credentials, host string, port int) string {
	return fmt.Sprintf("mongodb://%s:%s@%s/%s?authSource=admin",
		url.PathEscape(c["user"]), url.PathEscape(c["password"]), hostPort(host, port), c["database"])
}

// AppEnv gives apps the URL under the names common drivers and frameworks read, and its
// parts.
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

// BuildHints add PHP's mongodb extension, which the driver needs.
func (mongodb) BuildHints() map[string]string {
	return map[string]string{"RAILPACK_PHP_EXTENSIONS": "mongodb"}
}

// BackupCommand writes a gzipped mongodump archive of every database on the server.
func (mongodb) BackupCommand(c Credentials) []string {
	return mongoTool(c, "mongodump", "--quiet --archive --gzip")
}

// RestoreCommand loads a BackupCommand archive, dropping each collection before loading
// it, so the data matches the backup.
func (mongodb) RestoreCommand(c Credentials) []string {
	return mongoTool(c, "mongorestore", "--quiet --archive --gzip --drop")
}

// BackupExtension is "archive.gz".
func (mongodb) BackupExtension() string { return "archive.gz" }
