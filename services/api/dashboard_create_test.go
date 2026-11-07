// Tests for the new-service page and its forms (dashboard_create.go,
// dashboard_manage.go), and for helpers they share with deploys: volume sizes,
// multi-line variables and exec environments, and node connection errors.

package main

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"tarmac/api/engines"
	"testing"
)

// TestDoneKeepsQuery checks that a failed form action redirects back with its error
// added to the page's own query.
func TestDoneKeepsQuery(t *testing.T) {
	w := httptest.NewRecorder()
	done(w, httptest.NewRequest("POST", "/p/shop/production/services", nil), "/p/shop/production/services/new?kind=postgres", errors.New("name taken"), "")
	if got, want := w.Header().Get("Location"), "/p/shop/production/services/new?kind=postgres&error=name+taken"; got != want {
		t.Fatalf("Location = %q, want %q", got, want)
	}
}

// TestEngineTileNames checks the short names and blurbs the new-service page derives
// from engines' full names.
func TestEngineTileNames(t *testing.T) {
	for _, c := range []struct{ name, category, short, blurb string }{
		{"S3-compatible object storage (SeaweedFS)", "storage", "SeaweedFS", "S3-compatible buckets"},
		{"Valkey (Redis-compatible)", "cache", "Valkey", "Redis-compatible"},
		{"PostgreSQL", "database", "PostgreSQL", "SQL database"},
	} {
		e := engineChoice{Name: c.name, Category: c.category}
		if e.Short() != c.short || e.Blurb() != c.blurb {
			t.Errorf("%q: got %q / %q, want %q / %q", c.name, e.Short(), e.Blurb(), c.short, c.blurb)
		}
	}
}

// TestVolumeSizes checks parsing Docker's size strings and how a volume's limit and
// usage are shown.
func TestVolumeSizes(t *testing.T) {
	for in, want := range map[string]int64{"0B": 0, "29.83kB": 29830, "1.2GB": 1_200_000_000, "512MB": 512_000_000} {
		if got, ok := parseDockerSize(in); !ok || got != want {
			t.Errorf("parseDockerSize(%q) = %d, %v; want %d", in, got, ok, want)
		}
	}
	if _, ok := parseDockerSize("N/A"); ok {
		t.Error("N/A should not parse")
	}
	v := Volume{SizeMB: 5000, UsedBytes: 4_600_000_000}
	if v.Size() != "5 GB" || v.UsedPct() != 92 {
		t.Errorf("Size %q, UsedPct %v", v.Size(), v.UsedPct())
	}
	if (Volume{SizeMB: 500, UsedBytes: -1}).UsedPct() != -1 || (Volume{SizeMB: 1500}).Size() != "1.5 GB" {
		t.Error("unmeasured or fractional sizes")
	}
	for in, want := range map[string]int{"": 0, "5": 5000, "0.5": 500} {
		if got, err := formSizeMB(in); err != nil || got != want {
			t.Errorf("formSizeMB(%q) = %d, %v", in, got, err)
		}
	}
	if defaultVolumeName("web", "/var/www/storage") != "web-var-www-storage" {
		t.Error(defaultVolumeName("web", "/var/www/storage"))
	}
}

// TestMultilineEnv checks that values with newlines stay out of env files and reach the
// docker client's environment instead.
func TestMultilineEnv(t *testing.T) {
	key := "-----BEGIN KEY-----\nabc\n-----END KEY-----"
	path, cleanup, err := writeEnvFile(map[string]string{"A": "1", "PRIVATE_KEY": key})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if string(b) != "A=1\n" {
		t.Fatalf("env file = %q", b)
	}
	args, env := withMultilineEnv([]string{"run", "--env-file", path, "nginx"})
	if strings.Join(args, " ") != "run --env-file "+path+" -e PRIVATE_KEY nginx" || len(env) != 1 || env[0] != "PRIVATE_KEY="+key {
		t.Fatalf("args %q env %q", args, env)
	}
	cleanup()
	if args, env := withMultilineEnv([]string{"run", "--env-file", path, "nginx"}); len(args) != 4 || env != nil {
		t.Fatalf("after cleanup: %q %q", args, env)
	}
}

// TestExecEnv checks that a command's leading engines.ExecEnv elements become docker
// exec -e options with values in the environment, that nothing later in the command
// (a user's console command) can pass for one, and that no engine command carries a
// password in its arguments.
func TestExecEnv(t *testing.T) {
	args, env, err := execArgs("c1", []string{engines.ExecEnv("REDISCLI_AUTH", "pw"), "valkey-cli", "ping"}, ExecOpts{Stdin: true})
	if err != nil || strings.Join(args, " ") != "exec -i -e REDISCLI_AUTH c1 valkey-cli ping" || len(env) != 1 || env[0] != "REDISCLI_AUTH=pw" {
		t.Fatalf("args %q env %q err %v", args, env, err)
	}
	// A console command is the user's text after sh -c: never an ExecEnv element, even
	// one built with the real marker, nor one spelled with the old fixed marker. Nor is
	// it passed on as an argument, where its value would show: the command is refused.
	for _, smuggled := range []string{engines.ExecEnv("DOCKER_HOST", "tcp://127.0.0.1:8123"), "\x00tarmac-env:DOCKER_HOST=tcp://127.0.0.1:8123"} {
		args, env, err := execArgs("c1", []string{"sh", "-c", smuggled}, ExecOpts{})
		if !errors.Is(err, engines.ErrMisplacedExecEnv) || env != nil || args != nil {
			t.Errorf("smuggled ExecEnv not refused: args %q env %q err %v", args, env, err)
		}
	}
	if env, argv, err := engines.SplitExecEnvs([]string{"\x00tarmac-env:K=v", "sh"}); err == nil || env != nil || argv != nil {
		t.Errorf("old fixed marker not refused: %q %q %v", env, argv, err)
	}
	// A misplaced ExecEnv element (a platform bug) is an error, never a literal argument
	// holding the marker and the secret, wherever it sits.
	for _, cmd := range [][]string{
		{"mysqladmin", engines.ExecEnv("MYSQL_PWD", "s3cr3t"), "ping"},
		{engines.ExecEnv("A", "1"), "sh", engines.ExecEnv("MYSQL_PWD", "s3cr3t")},
	} {
		if env, argv, err := engines.SplitExecEnvs(cmd); !errors.Is(err, engines.ErrMisplacedExecEnv) || env != nil || argv != nil {
			t.Errorf("misplaced ExecEnv in %q passed: env %q argv %q", engines.Redact(cmd), env, argv)
		}
		if args, _, err := execArgs("c1", cmd, ExecOpts{}); err == nil || args != nil {
			t.Errorf("execArgs took a misplaced ExecEnv: %q", engines.Redact(args))
		}
		c := dockerRuntime{}.ExecCommand(context.Background(), "c1", cmd, ExecOpts{})
		if out, err := c.CombinedOutput(); !errors.Is(err, engines.ErrMisplacedExecEnv) || strings.Contains(strings.Join(c.Args, " "), "s3cr3t") {
			t.Errorf("ExecCommand ran a misplaced ExecEnv: %q %v %s", c.Args, err, out)
		}
		if err := execIn(context.Background(), "c1", cmd, "", io.Discard, io.Discard); !errors.Is(err, engines.ErrMisplacedExecEnv) {
			t.Errorf("execIn ran a misplaced ExecEnv: %v", err)
		}
		// Nor does any other docker command take one (docker run with a container's args).
		c = dockerCmd(context.Background(), append([]string{"run", "--rm", "img"}, cmd...)...)
		if err := c.Run(); !errors.Is(err, engines.ErrMisplacedExecEnv) || strings.Contains(strings.Join(c.Args, " "), "s3cr3t") {
			t.Errorf("docker took a misplaced ExecEnv: %q %v", c.Args, err)
		}
	}
	// A name the docker client reads for itself never goes into its environment.
	args, env, _ = execArgs("c1", []string{engines.ExecEnv("DOCKER_HOST", "tcp://x:2375"), "sh"}, ExecOpts{})
	if strings.Join(args, " ") != "exec -e DOCKER_HOST=tcp://x:2375 c1 sh" || env != nil {
		t.Fatalf("reserved name: args %q env %q", args, env)
	}
	if got := strings.Join(engines.Redact([]string{engines.ExecEnv("MYSQL_PWD", "secret"), "mysqladmin"}), " "); strings.Contains(got, "secret") {
		t.Fatalf("Redact = %q", got)
	}
	// No engine command carries a password in plain sight any more.
	for _, typ := range []string{"redis", "valkey", "mysql", "mongodb"} {
		e, _ := engines.Get(typ)
		c := e.NewCredentials("db")
		c["password"], c["root_password"] = "pw-0123456789", "root-0123456789"
		cmds := [][]string{e.ReadyCheck(c), e.Container("1", c).Args}
		if b, ok := e.(engines.Backuper); ok {
			cmds = append(cmds, b.BackupCommand(c), b.RestoreCommand(c))
		}
		for _, cmd := range cmds {
			if _, _, err := engines.SplitExecEnvs(cmd); err != nil {
				t.Errorf("%s: an ExecEnv element after the command starts in %q", typ, engines.Redact(cmd))
			}
			for _, a := range cmd {
				if _, _, isEnv := engines.SplitExecEnv(a); !isEnv && strings.Contains(a, "0123456789") {
					t.Errorf("%s: a password in %q", typ, engines.Redact(cmd))
				}
			}
		}
	}
}

// TestIsNodeConnError checks which errors count as the link to a node failing (worth
// waiting out) rather than the command failing.
func TestIsNodeConnError(t *testing.T) {
	for _, msg := range []string{
		"exit status 1: Cannot connect to the Docker daemon at unix:///x/var/nodes/node-3.sock. Is the docker daemon running?",
		`error during connect: Post "http://%2Fx%2Fnode-2.sock/v1.54/images/load": write unix ->/x/node-2.sock: write: broken pipe`,
		"dial unix /x/var/nodes/node-1.sock: connect: no such file or directory",
	} {
		if !isNodeConnError(msg) {
			t.Errorf("not seen as a link error: %s", msg)
		}
	}
	for _, msg := range []string{"Error response from daemon: No such container: x", "exit status 1: ERROR 1045 (28000): Access denied", "build failed: npm ERR!"} {
		if isNodeConnError(msg) {
			t.Errorf("wrongly seen as a link error: %s", msg)
		}
	}
}
