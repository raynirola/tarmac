// Tests for an InstanceSpec as Docker takes it (runtime_spec.go) and docker exec's
// arguments (runtime_exec.go).

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestSpecCreate checks a spec's container create request, in full and bare.
func TestSpecCreate(t *testing.T) {
	spec := InstanceSpec{Name: "c1", Image: "img", Entrypoint: "/bin/sh", Command: []string{"-c", "run"}, Network: "net",
		Aliases: []string{"web"}, Labels: []string{"tarmac.service=s1", "tarmac.service.name=web"},
		Mounts: []Mount{{Volume: "v1", Path: "/data"}}, Publish: &Publish{HostIP: "127.0.0.1", HostPort: 9000, Port: 8080},
		CPU: 0.5, MemoryMB: 256, ExtraHosts: []string{"host.docker.internal:host-gateway"}}
	c, err := spec.create()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(c)
	want := `{"Image":"img","Entrypoint":["/bin/sh"],"Cmd":["-c","run"],"Labels":{"tarmac.service":"s1","tarmac.service.name":"web"},` +
		`"ExposedPorts":{"8080/tcp":{}},"HostConfig":{"Binds":["v1:/data"],"NetworkMode":"net",` +
		`"PortBindings":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"9000"}]},"RestartPolicy":{"Name":"unless-stopped"},` +
		`"NanoCpus":500000000,"Memory":268435456,"MemorySwap":268435456,"PidsLimit":4096,` +
		`"LogConfig":{"Type":"json-file","Config":{"max-file":"3","max-size":"10485760"}},"ExtraHosts":["host.docker.internal:host-gateway"]},` +
		`"NetworkingConfig":{"EndpointsConfig":{"net":{"Aliases":["web"]}}}}`
	if string(b) != want {
		t.Errorf("create body:\n got %s\nwant %s", b, want)
	}
	// No command: the image's own. No restart for one-off runs.
	c, _ = InstanceSpec{Image: "img", NoRestart: true}.create()
	if c.Cmd != nil || c.HostConfig.RestartPolicy.Name != "" || c.NetworkingConfig != nil {
		t.Errorf("bare spec: %+v", c)
	}
}

// TestEnvFile reads env files as docker run --env-file does, multi-line values included.
func TestEnvFile(t *testing.T) {
	env := map[string]string{"A": "1", "B": "x=y", "KEY": "-----BEGIN-----\nabc\n-----END-----"}
	path, cleanup, err := writeEnvFile(env)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	got, err := envFile(path)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	want := []string{"A=1", "B=x=y", "KEY=-----BEGIN-----\nabc\n-----END-----"}
	if !slices.Equal(got, want) {
		t.Errorf("envFile = %q, want %q", got, want)
	}

	f := filepath.Join(t.TempDir(), "env")
	os.WriteFile(f, []byte("# comment\n\n  C=3\nTARMAC_TEST_FROM_ENV\nTARMAC_TEST_UNSET\n"), 0o600)
	t.Setenv("TARMAC_TEST_FROM_ENV", "here")
	got, _ = envFile(f)
	if want := []string{"C=3", "TARMAC_TEST_FROM_ENV=here"}; !slices.Equal(got, want) {
		t.Errorf("envFile = %q, want %q", got, want)
	}
}

// TestInstanceSpecArgs checks the Docker runtime starts containers with the same flags as
// before it existed.
func TestInstanceSpecArgs(t *testing.T) {
	spec := InstanceSpec{Name: "c1", Image: "nginx:1", Entrypoint: "/bin/sh", Command: []string{"-c", "run it"},
		EnvFile: "/tmp/env", Network: "net-e1", Aliases: []string{"web"}, Labels: []string{"tarmac.service=s1", "tarmac.deployment=d1"},
		Mounts: []Mount{{Volume: "tarmac-vol_1", Path: "/data"}}, Publish: &Publish{HostIP: "127.0.0.1", HostPort: 20001, Port: 8080},
		CPU: 0.5, MemoryMB: 256, ExtraHosts: []string{"gw:host-gateway"}}
	want := "--network net-e1 --network-alias web --env-file /tmp/env --label tarmac.service=s1 --label tarmac.deployment=d1 " +
		"-v tarmac-vol_1:/data -p 127.0.0.1:20001:8080 --cpus 0.5 --memory 256m --memory-swap 256m " +
		"--pids-limit 4096 --log-driver json-file --log-opt max-size=10485760 --log-opt max-file=3 --add-host gw:host-gateway " +
		"--entrypoint /bin/sh nginx:1 -c run it"
	if got := strings.Join(spec.args(), " "); got != want {
		t.Errorf("args:\n got %s\nwant %s", got, want)
	}
	if args, _, _ := execArgs("c1", []string{"psql"}, ExecOpts{Stdin: true, User: "postgres"}); strings.Join(args, " ") != "exec -i -u postgres c1 psql" {
		t.Errorf("exec args: %s", strings.Join(args, " "))
	}
	if args, _, _ := execArgs("c1", []string{"sh"}, ExecOpts{TTY: true}); strings.Join(args, " ") != "exec -i -t -e TERM=xterm-256color c1 sh" {
		t.Errorf("tty exec args: %s", strings.Join(args, " "))
	}
}
