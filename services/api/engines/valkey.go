package engines

import (
	"fmt"
	"strconv"
)

func init() { Register(valkey{}) }

// valkey is the open-source Redis fork; apps use it through any Redis client.
type valkey struct{}

func (valkey) Type() string       { return "valkey" }
func (valkey) Category() string   { return "cache" }
func (valkey) Name() string       { return "Valkey (Redis-compatible)" }
func (valkey) Versions() []string { return []string{"8"} }

func (valkey) NewCredentials(string) Credentials {
	return Credentials{"password": Password()}
}

func (valkey) Container(version string, c Credentials) Container {
	return Container{
		Image:   "valkey/valkey:" + version + "-alpine",
		Port:    6379,
		DataDir: "/data",
		Args:    []string{"valkey-server", "--requirepass", c["password"], "--appendonly", "yes"},
	}
}

func (valkey) BuildHints() map[string]string {
	return map[string]string{"RAILPACK_PHP_EXTENSIONS": "redis"}
}

func (valkey) ReadyCheck(c Credentials) []string {
	return []string{"valkey-cli", "--no-auth-warning", "-a", c["password"], "ping"}
}

func (valkey) URL(c Credentials, host string, port int) string {
	return fmt.Sprintf("redis://default:%s@%s", c["password"], hostPort(host, port))
}

func (v valkey) AppEnv(c Credentials, host string, port int) map[string]string {
	return map[string]string{
		"REDIS_URL":      v.URL(c, host, port),
		"REDIS_HOST":     host,
		"REDIS_PORT":     strconv.Itoa(port),
		"REDIS_PASSWORD": c["password"],
	}
}

func (valkey) Settings() []Setting {
	return []Setting{
		{Key: "maxmemory", Description: "memory limit before eviction, e.g. 256mb (0 = no limit)", Default: "0", Pattern: `^(0|[0-9]+(kb|mb|gb))$`},
		{Key: "maxmemory-policy", Description: "what to evict at the limit", Default: "noeviction",
			Choices: []string{"noeviction", "allkeys-lru", "allkeys-lfu", "allkeys-random", "volatile-lru", "volatile-lfu", "volatile-random", "volatile-ttl"}},
		{Key: "persistence", Description: "aof: every write is logged; rdb: periodic snapshots; none: memory only", Default: "aof",
			Choices: []string{"aof", "rdb", "none"}},
	}
}

func (valkey) Configure(spec *Container, _ Credentials, s map[string]string) {
	spec.Args = append(spec.Args[:3:3], "--maxmemory", s["maxmemory"], "--maxmemory-policy", s["maxmemory-policy"])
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
func (valkey) ApplyCommands(Credentials, map[string]string) [][]string { return nil }
