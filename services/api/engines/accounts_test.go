package engines

import (
	"strings"
	"testing"
)

// adminSecrets are the credentials' values only the platform may hold.
func adminSecrets(e Engine, c Credentials) []string {
	var s []string
	if _, ok := e.(AppAccounts); ok && c["password"] != "" {
		s = append(s, c["password"])
	}
	if c["root_password"] != "" {
		s = append(s, c["root_password"])
	}
	return s
}

func TestAppsNeverGetAnAdminAccount(t *testing.T) {
	for _, e := range All() {
		c := e.NewCredentials("my-db")
		env := e.AppEnv(c, "host", 1234)
		env["(connection URL)"] = e.URL(c, "127.0.0.1", 5433)
		if r, ok := e.(Replicable); ok {
			for k, v := range r.ReplicaEnv(c, "rep", 1) {
				env[k] = v
			}
		}
		if p, ok := e.(Poolable); ok {
			for k, v := range p.PoolerEnv(c, "pool", 1) {
				env[k] = v
			}
		}
		for k, v := range env {
			for _, secret := range adminSecrets(e, c) {
				if strings.Contains(v, secret) {
					t.Errorf("%s: %s holds an admin password", e.Type(), k)
				}
			}
		}
		if _, ok := e.(AppAccounts); ok {
			if c.AppUser() == "" || c.AppPassword() == "" || c.AppPassword() == c["password"] {
				t.Errorf("%s: no app account of its own: %v", e.Type(), c)
			}
			if c[UserKey(e)] != c.AppUser() || c[PasswordKey(e)] != c.AppPassword() {
				t.Errorf("%s: the keys apps' credentials are under don't select the app account", e.Type())
			}
		}
	}
}

func TestAccountKeys(t *testing.T) {
	my, _ := Get("mysql")
	pg, _ := Get("postgres")
	if UserKey(my) != "user" || PasswordKey(my) != "password" {
		t.Error("MySQL's one account is the app's")
	}
	if UserKey(pg) != AppUserKey || PasswordKey(pg) != AppPasswordKey {
		t.Error("Postgres apps use the app account")
	}
}

func TestAppAccountCommandsKeepPasswordsOutOfArguments(t *testing.T) {
	for _, e := range All() {
		acc, ok := e.(AppAccounts)
		if !ok {
			continue
		}
		c := e.NewCredentials("db")
		for _, cmd := range acc.AppAccountCommands(c) {
			_, argv, err := SplitExecEnvs(cmd)
			if err != nil {
				t.Fatalf("%s: %v", e.Type(), err)
			}
			for _, a := range argv {
				if strings.Contains(a, c.AppPassword()) || strings.Contains(a, c["password"]) {
					t.Errorf("%s: a password is in %q", e.Type(), Redact(cmd))
				}
			}
		}
	}
}

func TestMongoAppAccount(t *testing.T) {
	m := mongodb{}
	c := m.NewCredentials("my-db")
	script := mongoAppAccountScript(c)
	for _, want := range []string{`{ role: 'readWrite', db: "my_db" }`, `{ role: 'dbAdmin', db: "my_db" }`, `a.createUser({ user: "app"`, `a.updateUser("app"`,
		"process.env.TARMAC_MONGO_APP_PASSWORD"} {
		if !strings.Contains(script, want) {
			t.Errorf("missing %q in:\n%s", want, script)
		}
	}
	if strings.Contains(script, "root") || strings.Contains(script, "AnyDatabase") {
		t.Errorf("the app account gets more than its database:\n%s", script)
	}
	if u := m.URL(c, "h", 1); u != "mongodb://app:"+c.AppPassword()+"@h:1/my_db?authSource=admin" {
		t.Errorf("URL %s", u)
	}
	set := strings.Join(Redact(MongoSetPassword(c, "new")), " ")
	if !strings.Contains(set, `changeUserPassword("app"`) {
		t.Errorf("rotation changes another account: %s", set)
	}
	env, argv, _ := SplitExecEnvs(m.RestoreCommand(c))
	if !strings.Contains(argv[len(argv)-1], "mongorestore") || !strings.Contains(argv[len(argv)-1], `exec mongosh --quiet --eval "$TARMAC_MONGO_SCRIPT"`) || len(env) != 3 {
		t.Errorf("a restore doesn't bring the app account in line: %q", Redact(m.RestoreCommand(c)))
	}
}

func TestRabbitAppAccount(t *testing.T) {
	r := rabbitmq{}
	c := r.NewCredentials("q")
	cmd := r.AppAccountCommands(c)[0]
	if cmd[len(cmd)-1] != "app" {
		t.Errorf("command: %q", Redact(cmd))
	}
	for _, want := range []string{`set_user_tags "$1"` + "\n", `set_permissions -p / "$1" '.*' '.*' '.*'`, `rabbitmqctl -q add_user "$1"` + "\n", `rabbitmqctl -q change_password "$1"` + "\n"} {
		if !strings.Contains(rabbitAppAccount, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(rabbitAppAccount, "administrator") {
		t.Error("the app account is tagged administrator")
	}
	if u := r.URL(c, "h", 1); u != "amqp://app:"+c.AppPassword()+"@h:1" {
		t.Errorf("URL %s", u)
	}
}

func TestKeyValueAccounts(t *testing.T) {
	k, _ := Get("valkey")
	c := k.NewCredentials("cache")
	spec := k.Container("8", c)
	for _, a := range spec.Args {
		if strings.Contains(a, c["password"]) || strings.Contains(a, c.AppPassword()) {
			t.Error("a password is in the server's arguments")
		}
	}
	if !strings.Contains(spec.Args[2], `user default on >%s ~* &* +@all -@admin\nuser tarmac on >%s ~* &* +@all`) {
		t.Errorf("users: %s", spec.Args[2])
	}
	if spec.Env["TARMAC_KV_APP_PASSWORD"] != c.AppPassword() || spec.Env["TARMAC_KV_PASSWORD"] != c["password"] {
		t.Errorf("env: %v", spec.Env)
	}
	if got := strings.Join(Redact(KeyValueClient("valkey-cli", c)), " "); got != "REDISCLI_AUTH=… VALKEYCLI_AUTH=… valkey-cli --user tarmac" {
		t.Errorf("platform client: %s", got)
	}
	env, _, _ := SplitExecEnvs(k.ReadyCheck(c))
	if env[0] != "REDISCLI_AUTH="+c["password"] {
		t.Error("the platform's checks don't sign in as the admin user")
	}
	if !strings.Contains(strings.Join(k.(keyValue).RestoreCommand(c), " "), "valkey-cli --user tarmac DEBUG RELOAD") {
		t.Error("restores don't run as the admin user")
	}
	if u := k.URL(c, "h", 1); u != "redis://default:"+c.AppPassword()+"@h:1" {
		t.Errorf("URL %s", u)
	}
}

func TestObjectStorageAppIdentityIsLimitedToItsBucket(t *testing.T) {
	s := seaweedfs{}
	c := s.NewCredentials("files")
	spec := s.Container("4.50", c)
	if strings.Contains(seaweedS3Config, "Admin") {
		t.Error("the app's identity is an admin")
	}
	if !strings.Contains(seaweedS3Config, `"actions":["Read:%s","Write:%s","List:%s","Tagging:%s"]`) ||
		strings.Count(seaweedS3Config, `"$S3_BUCKET"`) != 4 || spec.Env["S3_BUCKET"] != "files" {
		t.Errorf("the identity isn't limited to the bucket: %s %v", seaweedS3Config, spec.Env)
	}
}
