package engines

import (
	"maps"
	"regexp"
	"strings"
	"testing"
)

// passwords are the credentials' secret values.
func passwords(c Credentials) []string {
	var s []string
	for k, v := range c {
		if v != "" && (strings.Contains(k, "password") || strings.Contains(k, "secret")) {
			s = append(s, v)
		}
	}
	return s
}

// platformCommands are the commands the platform runs inside an engine's containers.
func platformCommands(e Engine, c Credentials) [][]string {
	cmds := [][]string{e.ReadyCheck(c)}
	if i, ok := e.(Initializer); ok {
		cmds = append(cmds, i.InitCommands(c)...)
	}
	if a, ok := e.(AppAccounts); ok {
		cmds = append(cmds, a.AppAccountCommands(c)...)
	}
	if b, ok := e.(Backuper); ok {
		cmds = append(cmds, b.BackupCommand(c), b.RestoreCommand(c))
	}
	if cf, ok := e.(Configurable); ok {
		settings := map[string]string{}
		for _, s := range cf.Settings() {
			settings[s.Key] = s.Default
		}
		cmds = append(cmds, cf.ApplyCommands(c, maps.Clone(settings))...)
	}
	if r, ok := e.(Restarter); ok {
		cmds = append(cmds, r.PendingRestart(c))
	}
	if r, ok := e.(Replicable); ok {
		cmds = append(cmds, r.ReplicationSetup(c)...)
		cmds = append(cmds, r.ReplicaReadyCheck(c))
	}
	if p, ok := e.(Poolable); ok {
		cmds = append(cmds, p.PoolerReadyCheck(c, "pool"))
	}
	return cmds
}

func TestEngineCommandsKeepPasswordsOutOfArguments(t *testing.T) {
	for _, e := range All() {
		c := e.NewCredentials("db")
		for _, cmd := range platformCommands(e, c) {
			if len(cmd) == 0 {
				continue
			}
			_, argv, err := SplitExecEnvs(cmd)
			if err != nil {
				t.Fatalf("%s: %v", e.Type(), err)
			}
			for _, a := range argv {
				for _, p := range passwords(c) {
					if strings.Contains(a, p) {
						t.Errorf("%s: a password is in the arguments of %q", e.Type(), Redact(cmd))
					}
				}
			}
		}
	}
}

func TestRabbitPasswordsGoInOnStdin(t *testing.T) {
	// Every rabbitmqctl that takes a password reads it from a pipe: none gets it, or
	// any variable, as an argument.
	for _, line := range strings.Split(rabbitAppAccount, "\n") {
		_, ctl, ok := strings.Cut(line, "rabbitmqctl")
		if !ok {
			continue
		}
		if strings.Contains(ctl, "PASSWORD") {
			t.Errorf("a password is in rabbitmqctl's arguments: %s", line)
		}
		if strings.Contains(ctl, "add_user") || strings.Contains(ctl, "change_password") {
			if !strings.HasPrefix(strings.TrimSpace(line), `printf '%s\n' "$TARMAC_RABBIT_APP_PASSWORD" | rabbitmqctl -q `) {
				t.Errorf("the password doesn't reach rabbitmqctl on stdin: %s", line)
			}
			if !regexp.MustCompile(`(add_user|change_password) "\$1"$`).MatchString(line) {
				t.Errorf("rabbitmqctl takes more than the user: %s", line)
			}
		}
	}
}

func TestObjectStorageOnlyServesS3OnTheNetwork(t *testing.T) {
	spec := seaweedfs{}.Container("4.50", seaweedfs{}.NewCredentials("files"))
	script := spec.Args[len(spec.Args)-1]
	for _, want := range []string{" -ip=127.0.0.1 ", " -ip.bind=127.0.0.1 ", " -s3.ip.bind=0.0.0.0 ", " -s3 ", " -s3.port=8333 "} {
		if !strings.Contains(script, want) {
			t.Errorf("weed server lacks %q: %s", want, script)
		}
	}
	if strings.Count(script, "0.0.0.0") != 1 {
		t.Errorf("more than the S3 gateway listens on the network: %s", script)
	}
	if spec.Port != 8333 {
		t.Errorf("the service's port is %d, not S3's", spec.Port)
	}
	// weed shell, which the platform manages the bucket with, finds the master on loopback.
	cmds := seaweedfs{}.InitCommands(Credentials{"bucket": "files"})
	cmds = append(cmds, seaweedfs{}.ApplyCommands(Credentials{"bucket": "files"}, map[string]string{"object_ttl": "7d"})...)
	for _, cmd := range cmds {
		if s := strings.Join(cmd, " "); !strings.Contains(s, "weed shell -master=127.0.0.1:9333") {
			t.Errorf("weed shell doesn't use the loopback master: %s", s)
		}
	}
}

func TestKeyValueAppClient(t *testing.T) {
	k, _ := Get("redis")
	c := k.NewCredentials("cache")
	cmd := KeyValueAppClient("redis-cli", c)
	if got := strings.Join(Redact(cmd), " "); got != "REDISCLI_AUTH=… VALKEYCLI_AUTH=… redis-cli --user default" {
		t.Errorf("app client: %s", got)
	}
	env, argv, err := SplitExecEnvs(cmd)
	if err != nil || env[0] != "REDISCLI_AUTH="+c.AppPassword() {
		t.Errorf("the app client doesn't sign in with the app password: %v", err)
	}
	for _, a := range argv {
		if strings.Contains(a, c["password"]) || strings.Contains(a, c.AppPassword()) {
			t.Error("a password is in the client's arguments")
		}
	}
}
