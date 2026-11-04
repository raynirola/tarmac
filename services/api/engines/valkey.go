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
