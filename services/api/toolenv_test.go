// Tests for the environment of the platform's own tools (toolenv.go) and how builds
// hand tenant variables to them (deploy_build.go, builders.go): no platform secret and
// no tenant setting of a tool's own reaches docker, buildx or Railpack, no secret value
// reaches the build log, and every environment builds in its own builder.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestToolReservedKey checks which variable names count as a tool's own settings.
func TestToolReservedKey(t *testing.T) {
	for _, k := range []string{"DOCKER_HOST", "docker_config", "BUILDKIT_HOST", "BUILDX_CONFIG", "HTTPS_PROXY", "http_proxy",
		"ALL_PROXY", "NO_PROXY", "PATH", "HOME", "LD_PRELOAD", "DYLD_INSERT_LIBRARIES", "SSL_CERT_FILE", "GIT_DIR",
		"GIT_CONFIG_COUNT", "MISE_DATA_DIR", "XDG_CONFIG_HOME", "OTEL_EXPORTER_OTLP_ENDPOINT", "GODEBUG", "SSH_AUTH_SOCK"} {
		if !toolReservedKey(k) {
			t.Errorf("%s isn't reserved", k)
		}
	}
	for _, k := range []string{"DATABASE_URL", "APP_KEY", "RAILPACK_BUILD_CMD", "NODE_ENV", "GOOGLE_CLIENT_ID", "PGPASSWORD",
		"REDISCLI_AUTH", "TARMAC_SQL", "MYSQL_PWD", "HOMEPAGE_URL", "PATHNAME"} {
		if toolReservedKey(k) {
			t.Errorf("%s is reserved", k)
		}
	}
}

// TestToolEnv checks a tool's environment holds only the platform's few entries and the
// values passed to it: none of the API's secrets, no passed value under a tool's own
// name, and the node's Docker daemon in place of the operator's.
func TestToolEnv(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://platform-secret")
	t.Setenv("S3_SECRET_KEY", "platform-secret")
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("HOME", "/home/tarmac")
	t.Setenv("DOCKER_HOST", "unix:///operator.sock")
	t.Setenv("DOCKER_CONTEXT", "colima")

	env := toolEnv("", "APP_KEY=k", "PATH=/evil", "HTTPS_PROXY=http://evil", "DOCKER_HOST=tcp://evil:2375")
	got := envMap(env)
	if got["APP_KEY"] != "k" || got["PATH"] != "/usr/bin:/bin" || got["HOME"] != "/home/tarmac" ||
		got["DOCKER_HOST"] != "unix:///operator.sock" || got["DOCKER_CONTEXT"] != "colima" {
		t.Errorf("toolEnv = %q", env)
	}
	if strings.Contains(strings.Join(env, "\n"), "evil") || strings.Contains(strings.Join(env, "\n"), "platform-secret") {
		t.Errorf("toolEnv leaks: %q", env)
	}

	node := envMap(toolEnv("unix:///var/nodes/n1.sock"))
	if node["DOCKER_HOST"] != "unix:///var/nodes/n1.sock" || node["DOCKER_CONTEXT"] != "" {
		t.Errorf("node env = %v", node)
	}
}

// envMap reads KEY=value pairs as exec does: a duplicate key takes its last value.
func envMap(env []string) map[string]string {
	m := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

// TestPassEnvReserved checks a multi-line value under a name the docker client reads
// is passed in place, not through the client's environment.
func TestPassEnvReserved(t *testing.T) {
	if flags, env := passEnv("APP_CERT", "a\nb"); strings.Join(flags, " ") != "-e APP_CERT" || env != "APP_CERT=a\nb" {
		t.Errorf("app variable: %q %q", flags, env)
	}
	if flags, env := passEnv("DOCKER_HOST", "tcp://x"); strings.Join(flags, " ") != "-e DOCKER_HOST=tcp://x" || env != "" {
		t.Errorf("reserved name: %q %q", flags, env)
	}
}

// TestRailpackPrepareEnv runs railpackPrepare with a stand-in railpack that records its
// arguments and environment: tenant values reach it only by name, never under a tool's
// own name and never beside the API's secrets; those withheld are still declared as
// secrets in the plan; and the log names Railpack settings without their values.
func TestRailpackPrepareEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DATABASE_URL", "postgres://platform-secret")
	t.Setenv("PATH", "/usr/bin:/bin")
	script := filepath.Join(dir, "railpack")
	os.WriteFile(script, []byte(`#!/bin/sh
env > "`+dir+`/env.txt"
echo "$@" > "`+dir+`/args.txt"
while [ $# -gt 0 ]; do
  if [ "$1" = "--plan-out" ]; then echo '{"secrets":["APP_SECRET"],"steps":[]}' > "$2"; fi
  shift
done
`), 0o755)
	src := filepath.Join(dir, "src")
	os.Mkdir(src, 0o755)
	config := []string{"APP_SECRET=s3cr3t-value", "DOCKER_HOST=tcp://evil:2375", "HTTPS_PROXY=http://evil:8080", "RAILPACK_BUILD_CMD=make s3cr3t-cmd"}

	var log bytes.Buffer
	plan, _, err := (&server{railpack: script}).railpackPrepare(context.Background(), src, config, deployLog{&log})
	if err != nil {
		t.Fatal(err)
	}
	envOut, _ := os.ReadFile(filepath.Join(dir, "env.txt"))
	argsOut, _ := os.ReadFile(filepath.Join(dir, "args.txt"))
	env := string(envOut)
	if !strings.Contains(env, "APP_SECRET=s3cr3t-value") || !strings.Contains(env, "RAILPACK_BUILD_CMD=make s3cr3t-cmd") {
		t.Errorf("tenant values missing from railpack's environment:\n%s", env)
	}
	if strings.Contains(env, "platform-secret") || strings.Contains(env, "evil") {
		t.Errorf("railpack's environment leaks:\n%s", env)
	}
	if args := string(argsOut); !strings.Contains(args, "--env APP_SECRET") || strings.Contains(args, "DOCKER_HOST") || strings.Contains(args, "s3cr3t") {
		t.Errorf("railpack args: %s", args)
	}
	var p struct{ Secrets []string }
	b, _ := os.ReadFile(plan)
	json.Unmarshal(b, &p)
	if !slices.Contains(p.Secrets, "APP_SECRET") || !slices.Contains(p.Secrets, "DOCKER_HOST") || !slices.Contains(p.Secrets, "HTTPS_PROXY") {
		t.Errorf("plan secrets = %v", p.Secrets)
	}
	if l := log.String(); !strings.Contains(l, "build config: RAILPACK_BUILD_CMD") || strings.Contains(l, "s3cr3t") {
		t.Errorf("build log: %s", l)
	}
}

// TestWriteBuildSecrets checks each variable lands in its own private file named by a
// --secret option, and the files go on cleanup.
func TestWriteBuildSecrets(t *testing.T) {
	args, cleanup, err := writeBuildSecrets([]string{"A=1", "B=two=2\nlines"})
	if err != nil {
		t.Fatal(err)
	}
	if len(args) != 4 || args[0] != "--secret" || !strings.HasPrefix(args[1], "id=A,src=") || !strings.HasPrefix(args[3], "id=B,src=") {
		t.Fatalf("args = %q", args)
	}
	path := strings.TrimPrefix(args[3], "id=B,src=")
	b, err := os.ReadFile(path)
	info, _ := os.Stat(path)
	if err != nil || string(b) != "two=2\nlines" || info.Mode().Perm() != 0o600 {
		t.Errorf("secret file %s: %q %v %v", path, b, err, info.Mode())
	}
	cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("secret file left behind: %v", err)
	}
	if got := secretSpec("K", "/tmp/a,b"); got != `id=K,"src=/tmp/a,b"` {
		t.Errorf("secretSpec quoting = %s", got)
	}
}

// TestBuilderPerEnvironment checks environments of one workspace (a preview, say) never
// share a builder, and which builders pruning removes.
func TestBuilderPerEnvironment(t *testing.T) {
	prod, preview := builderName("ws_ab12", "env_cd34"), builderName("ws_ab12", "env_ef56")
	if prod == preview || prod != "tarmac-ws-ab12-env-cd34" {
		t.Errorf("builder names %s, %s", prod, preview)
	}
	old := dataDir
	dataDir = t.TempDir()
	defer func() { dataDir = old }()
	now := time.Now()
	os.MkdirAll(filepath.Join(dataDir, "builders"), 0o755)
	os.WriteFile(builderMarker(prod), []byte(builderVersion), 0o644)
	os.WriteFile(builderMarker(preview), []byte(builderVersion), 0o644)
	os.Chtimes(builderMarker(preview), now.Add(-8*24*time.Hour), now.Add(-8*24*time.Hour))
	if builderExpired(prod, now) || !builderExpired(preview, now) {
		t.Error("expiry by last build is wrong")
	}
	if !builderExpired("tarmac-ws-ab12", now) {
		t.Error("a workspace-wide builder from before isn't removed")
	}
	if !builderExpired(builderName("ws_ab12", "env_9999"), now) {
		t.Error("a builder with no marker is kept")
	}
	builderUsed.Store(preview, now)
	defer builderUsed.Delete(preview)
	if builderExpired(preview, now) {
		t.Error("a builder in use is removed")
	}
}

// TestCheckCommand checks console commands with a NUL byte are refused.
func TestCheckCommand(t *testing.T) {
	if checkCommand("ls -la; echo $HOME") != nil {
		t.Error("ordinary command refused")
	}
	if checkCommand("\x00tarmac-env:DOCKER_HOST=tcp://127.0.0.1:8123") == nil {
		t.Error("NUL byte accepted")
	}
}
