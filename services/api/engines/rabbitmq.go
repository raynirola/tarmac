package engines

import (
	"fmt"
	"strconv"
)

func init() { Register(rabbitmq{}) }

type rabbitmq struct{}

func (rabbitmq) Type() string       { return "rabbitmq" }
func (rabbitmq) Category() string   { return "queue" }
func (rabbitmq) Name() string       { return "RabbitMQ" }
func (rabbitmq) Versions() []string { return []string{"4"} }

func (rabbitmq) NewCredentials(string) Credentials {
	return Credentials{"user": "neo", "password": Password()}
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
