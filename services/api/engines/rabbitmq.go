package engines

import (
	"fmt"
	"strconv"
	"strings"
)

func init() { Register(rabbitmq{}) }

type rabbitmq struct{}

func (rabbitmq) Type() string       { return "rabbitmq" }
func (rabbitmq) Category() string   { return "queue" }
func (rabbitmq) Name() string       { return "RabbitMQ" }
func (rabbitmq) Versions() []string { return []string{"4"} }

func (rabbitmq) NewCredentials(string) Credentials {
	return Credentials{"user": "tarmac", "password": Password()}
}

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

func (rabbitmq) ReadyCheck(Credentials) []string {
	return []string{"rabbitmq-diagnostics", "-q", "check_port_connectivity"}
}

func (rabbitmq) URL(c Credentials, host string, port int) string {
	return fmt.Sprintf("amqp://%s:%s@%s", c["user"], c["password"], hostPort(host, port))
}

func (r rabbitmq) AppEnv(c Credentials, host string, port int) map[string]string {
	url := r.URL(c, host, port)
	return map[string]string{
		"AMQP_URL":          url,
		"RABBITMQ_URL":      url,
		"RABBITMQ_HOST":     host,
		"RABBITMQ_PORT":     strconv.Itoa(port),
		"RABBITMQ_USER":     c["user"],
		"RABBITMQ_PASSWORD": c["password"],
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

func (rabbitmq) Configure(*Container, Credentials, map[string]string) {}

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
