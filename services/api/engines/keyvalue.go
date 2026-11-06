// Redis and Valkey: one engine type serving both, since Valkey is Redis's open-source
// fork with the same server, protocol and settings.

package engines

import (
	"fmt"
	"strconv"
)

// init registers Valkey and Redis.
func init() {
	Register(keyValue{typ: "valkey", name: "Valkey (Redis-compatible)", image: "valkey/valkey", server: "valkey-server", cli: "valkey-cli", versions: []string{"8"}})
	Register(keyValue{typ: "redis", name: "Redis", image: "redis", server: "redis-server", cli: "redis-cli", versions: []string{"8", "7"}})
}

// keyValue is Redis, or Valkey, its open-source fork: the same server, protocol and
// settings under other names. Apps use either through any Redis client.
type keyValue struct {
	typ, name, image, server, cli string
	versions                      []string
}

// Type is "valkey" or "redis".
func (k keyValue) Type() string { return k.typ }

// Category is "cache".
func (keyValue) Category() string { return "cache" }

// Name is the server's human-readable name.
func (k keyValue) Name() string { return k.name }

// Versions are the server's supported major versions, default first.
func (k keyValue) Versions() []string { return k.versions }

// CLI is the server's command-line client, inside its container.
func (k keyValue) CLI() string { return k.cli }

// NewCredentials makes the server's password; there's no user or database name.
func (keyValue) NewCredentials(string) Credentials {
	return Credentials{"password": Password()}
}

// Container runs the Alpine image of version with the password set and append-only
// persistence on.
func (k keyValue) Container(version string, c Credentials) Container {
	return Container{
		Image:   k.image + ":" + version + "-alpine",
		Port:    6379,
		DataDir: "/data",
		// The password goes in a config file written from the environment, not in the
		// server's arguments (where any process listing shows it); the image's entrypoint
		// then starts the server as its own user. DEBUG, for restores (RestoreCommand),
		// only from inside the container.
		Env: map[string]string{"TARMAC_KV_PASSWORD": c["password"]},
		Args: []string{"sh", "-c", `printf 'requirepass %s\n' "$TARMAC_KV_PASSWORD" > /tmp/tarmac-auth.conf && chmod 644 /tmp/tarmac-auth.conf && exec docker-entrypoint.sh ` + k.server + ` /tmp/tarmac-auth.conf "$@"`, "sh",
			"--enable-debug-command", "local", "--appendonly", "yes"},
	}
}

// kvArgs is how many of the server's arguments stay fixed; Configure appends after them.
const kvArgs = 6

// auth gives the client the password through its environment.
func (k keyValue) auth(c Credentials) []string {
	return []string{ExecEnv("REDISCLI_AUTH", c["password"]), ExecEnv("VALKEYCLI_AUTH", c["password"])}
}

// BuildHints add PHP's redis extension.
func (keyValue) BuildHints() map[string]string {
	return map[string]string{"RAILPACK_PHP_EXTENSIONS": "redis"}
}

// ReadyCheck pings the server with its client.
func (k keyValue) ReadyCheck(c Credentials) []string {
	return append(k.auth(c), k.cli, "ping")
}

// URL is a redis:// URL for the default user.
func (keyValue) URL(c Credentials, host string, port int) string {
	return fmt.Sprintf("redis://default:%s@%s", c["password"], hostPort(host, port))
}

// AppEnv gives apps REDIS_URL and its parts.
func (k keyValue) AppEnv(c Credentials, host string, port int) map[string]string {
	return map[string]string{
		"REDIS_URL":      k.URL(c, host, port),
		"REDIS_HOST":     host,
		"REDIS_PORT":     strconv.Itoa(port),
		"REDIS_PASSWORD": c["password"],
	}
}

// Settings are the memory limit, what's evicted at it, and how data persists.
func (keyValue) Settings() []Setting {
	return []Setting{
		{Key: "maxmemory", Description: "memory limit before eviction, e.g. 256mb (0 = no limit)", Default: "0", Pattern: `^(0|[0-9]+(kb|mb|gb))$`},
		{Key: "maxmemory-policy", Description: "what to evict at the limit", Default: "noeviction",
			Choices: []string{"noeviction", "allkeys-lru", "allkeys-lfu", "allkeys-random", "volatile-lru", "volatile-lfu", "volatile-random", "volatile-ttl"}},
		{Key: "persistence", Description: "aof: every write is logged; rdb: periodic snapshots; none: memory only", Default: "aof",
			Choices: []string{"aof", "rdb", "none"}},
	}
}

// Configure puts the settings in the server's arguments, after the fixed ones.
func (keyValue) Configure(spec *Container, _ Credentials, s map[string]string) {
	spec.Args = append(spec.Args[:kvArgs:kvArgs], "--maxmemory", s["maxmemory"], "--maxmemory-policy", s["maxmemory-policy"])
	switch s["persistence"] {
	case "aof":
		spec.Args = append(spec.Args, "--appendonly", "yes")
	case "rdb":
		spec.Args = append(spec.Args, "--appendonly", "no", "--save", "3600 1 300 100 60 10000")
	default:
		spec.Args = append(spec.Args, "--appendonly", "no", "--save", "")
	}
}

// ApplyCommands is nil: settings live in the server's arguments, so changing them
// recreates the container (with its data) to keep them across restarts.
func (keyValue) ApplyCommands(Credentials, map[string]string) [][]string { return nil }

// BackupCommand streams an RDB snapshot from the server through its client.
func (k keyValue) BackupCommand(c Credentials) []string {
	return append(k.auth(c), k.cli, "--rdb", "-")
}

// RestoreCommand writes the snapshot as the server's data file and loads it in place
// (DEBUG RELOAD NOSAVE: without saving the current data over it first), then rewrites
// the append-only log from it, so the restored data is what a restart loads too.
func (k keyValue) RestoreCommand(c Credentials) []string {
	cli := k.cli // authenticated by its environment
	return append(k.auth(c), "sh", "-c", `set -e
cat > /data/dump.rdb.restoring
mv /data/dump.rdb.restoring /data/dump.rdb
`+cli+` DEBUG RELOAD NOSAVE | grep -qx OK || { echo "reloading the snapshot failed" >&2; exit 1; }
if [ "$(`+cli+` CONFIG GET appendonly | tail -1)" = yes ]; then `+cli+` BGREWRITEAOF >/dev/null; fi`)
}

// BackupExtension is "rdb".
func (keyValue) BackupExtension() string { return "rdb" }

// UpgradesInPlace: a newer server reads an older one's data files, so a major upgrade
// is a restart on the new version.
func (keyValue) UpgradesInPlace() bool { return true }
