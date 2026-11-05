package main

import (
	"strings"
	"testing"
)

// The Docker runtime starts containers with the same flags as before it existed.
func TestInstanceSpecArgs(t *testing.T) {
	spec := InstanceSpec{Name: "c1", Image: "nginx:1", Entrypoint: "/bin/sh", Command: []string{"-c", "run it"},
		EnvFile: "/tmp/env", Network: "net-e1", Aliases: []string{"web"}, Labels: []string{"tarmac.service=s1", "tarmac.deployment=d1"},
		Mounts: []Mount{{Volume: "tarmac-vol_1", Path: "/data"}}, Publish: &Publish{HostIP: "127.0.0.1", HostPort: 20001, Port: 8080},
		CPU: 0.5, MemoryMB: 256, ExtraHosts: []string{"gw:host-gateway"}}
	want := "--network net-e1 --network-alias web --env-file /tmp/env --label tarmac.service=s1 --label tarmac.deployment=d1 " +
		"-v tarmac-vol_1:/data -p 127.0.0.1:20001:8080 --cpus 0.5 --memory 256m --memory-swap 256m --add-host gw:host-gateway " +
		"--entrypoint /bin/sh nginx:1 -c run it"
	if got := strings.Join(spec.args(), " "); got != want {
		t.Errorf("args:\n got %s\nwant %s", got, want)
	}
	if got := strings.Join(execArgs("c1", []string{"psql"}, ExecOpts{Stdin: true, User: "postgres"}), " "); got != "exec -i -u postgres c1 psql" {
		t.Errorf("exec args: %s", got)
	}
	if got := strings.Join(execArgs("c1", []string{"sh"}, ExecOpts{TTY: true}), " "); got != "exec -i -t -e TERM=xterm-256color c1 sh" {
		t.Errorf("tty exec args: %s", got)
	}
}
