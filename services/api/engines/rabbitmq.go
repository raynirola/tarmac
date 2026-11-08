// RabbitMQ, with quorum queues by default and settings applied as a policy on every
// queue.

package engines

import (
	"fmt"
	"strconv"
	"strings"
)

// init registers RabbitMQ.
func init() { Register(rabbitmq{}) }

// rabbitmq is RabbitMQ.
type rabbitmq struct{}

// Type is "rabbitmq".
func (rabbitmq) Type() string { return "rabbitmq" }

// Category is "queue".
func (rabbitmq) Category() string { return "queue" }

// Name is "RabbitMQ".
func (rabbitmq) Name() string { return "RabbitMQ" }

// Versions are the supported major versions, default first.
func (rabbitmq) Versions() []string { return []string{"4"} }

// NewCredentials makes the default user, an administrator (the platform's), and the app
// account (AppAccountCommands).
func (r rabbitmq) NewCredentials(string) Credentials {
	return Credentials{"user": "tarmac", "password": Password(), AppUserKey: r.AppUser(), AppPasswordKey: Password()}
}

// AppUser is "app".
func (rabbitmq) AppUser() string { return "app" }

// rabbitAppAccount creates the app account if it isn't there, sets its password, takes
// away any tags (no management, policies or other users), and gives it the default
// virtual host, all of it. The password comes in through the environment and reaches
// rabbitmqctl on stdin (it reads it there when it's left out of the arguments), from
// the shell's own printf, so it's in no process's arguments.
const rabbitAppAccount = `set -e
if ! rabbitmqctl -q list_users | cut -f1 | grep -qx "$1"; then
  printf '%s\n' "$TARMAC_RABBIT_APP_PASSWORD" | rabbitmqctl -q add_user "$1"
fi
printf '%s\n' "$TARMAC_RABBIT_APP_PASSWORD" | rabbitmqctl -q change_password "$1"
rabbitmqctl -q set_user_tags "$1"
rabbitmqctl -q set_permissions -p / "$1" '.*' '.*' '.*'`

// AppAccountCommands bring the app account in line (rabbitAppAccount).
func (rabbitmq) AppAccountCommands(c Credentials) [][]string {
	return [][]string{{ExecEnv("TARMAC_RABBIT_APP_PASSWORD", c.AppPassword()), "sh", "-c", rabbitAppAccount, "sh", c.AppUser()}}
}

// Container runs the Alpine image of version with the default user set.
func (rabbitmq) Container(version string, c Credentials) Container {
	return Container{
		Image:   "rabbitmq:" + version + "-alpine",
		Port:    5672,
		DataDir: "/var/lib/rabbitmq",
		Env: map[string]string{
			"RABBITMQ_DEFAULT_USER": c["user"],
			"RABBITMQ_DEFAULT_PASS": c["password"],
		},
	}
}

// ReadyCheck succeeds once the broker accepts connections on its ports.
func (rabbitmq) ReadyCheck(Credentials) []string {
	return []string{"rabbitmq-diagnostics", "-q", "check_port_connectivity"}
}

// URL is an amqp:// URL for the app account and the default vhost.
func (rabbitmq) URL(c Credentials, host string, port int) string {
	return fmt.Sprintf("amqp://%s:%s@%s", c.AppUser(), c.AppPassword(), hostPort(host, port))
}

// AppEnv gives apps AMQP_URL, RABBITMQ_URL and their parts.
func (r rabbitmq) AppEnv(c Credentials, host string, port int) map[string]string {
	url := r.URL(c, host, port)
	return map[string]string{
		"AMQP_URL":          url,
		"RABBITMQ_URL":      url,
		"RABBITMQ_HOST":     host,
		"RABBITMQ_PORT":     strconv.Itoa(port),
		"RABBITMQ_USER":     c.AppUser(),
		"RABBITMQ_PASSWORD": c.AppPassword(),
	}
}

// Settings become a RabbitMQ policy on every queue. New queues default to quorum queues,
// which count deliveries: a message redelivered more than delivery_limit times is
// dead-lettered (or dropped, without a dead-letter exchange). Apps declare the
// dead-letter exchange and the queues bound to it.
func (rabbitmq) Settings() []Setting {
	return []Setting{
		{Key: "delivery_limit", Description: "redeliveries before a message is dead-lettered (quorum queues)", Default: "20", Pattern: `^[0-9]{1,6}$`},
		{Key: "dead_letter_exchange", Description: "exchange that failed and expired messages go to ('' = drop them)", Default: "", Pattern: `^[A-Za-z0-9._:-]{0,120}$`},
		{Key: "message_ttl", Description: "milliseconds a message may wait in a queue ('' = forever)", Default: "", Pattern: `^([0-9]{1,10})?$`},
		{Key: "max_length", Description: "messages a queue may hold before the oldest are dead-lettered ('' = unlimited)", Default: "", Pattern: `^([0-9]{1,10})?$`},
	}
}

// Configure does nothing: ApplyCommands sets everything on the running broker.
func (rabbitmq) Configure(*Container, Credentials, map[string]string) {}

// ApplyCommands makes quorum the default queue type and sets the tarmac-settings policy
// on every queue.
func (rabbitmq) ApplyCommands(_ Credentials, s map[string]string) [][]string {
	def := []string{fmt.Sprintf(`"delivery-limit":%s`, s["delivery_limit"])}
	if s["dead_letter_exchange"] != "" {
		def = append(def, fmt.Sprintf(`"dead-letter-exchange":%q`, s["dead_letter_exchange"]))
	}
	if s["message_ttl"] != "" {
		def = append(def, `"message-ttl":`+s["message_ttl"])
	}
	if s["max_length"] != "" {
		def = append(def, `"max-length":`+s["max_length"])
	}
	return [][]string{
		{"rabbitmqctl", "update_vhost_metadata", "/", "--default-queue-type", "quorum"},
		{"rabbitmqctl", "set_policy", "--apply-to", "queues", "--priority", "0", "tarmac-settings", ".*", "{" + strings.Join(def, ",") + "}"},
	}
}
