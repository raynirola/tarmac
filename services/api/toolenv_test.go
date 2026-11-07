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

// TestBuildSecrets checks build variables reach buildx as secrets in its environment,
// under the platform's own names (so a variable named like a buildx setting can't
// reconfigure it) and never in its arguments, and that a value too large for an
// environment goes in a 0600 file in a private directory, removed on cleanup and at
// start-up.
func TestBuildSecrets(t *testing.T) {
	old := dataDir
	dataDir = t.TempDir()
	defer func() { dataDir = old }()
	big := strings.Repeat("x", maxEnvSecret)
	set, err := buildSecrets([]string{"A=1", "DOCKER_HOST=tcp://evil:2375", "B=two=2\nlines", "BIG=" + big})
	if err != nil {
		t.Fatal(err)
	}
	if len(set.args) != 8 || set.args[1] != "id=A,env=TARMAC_BUILD_SECRET_0" || set.args[3] != "id=DOCKER_HOST,env=TARMAC_BUILD_SECRET_1" ||
		set.args[5] != "id=B,env=TARMAC_BUILD_SECRET_2" || !strings.HasPrefix(set.args[7], "id=BIG,src=") {
		t.Fatalf("args = %q", set.args)
	}
	if strings.Contains(strings.Join(set.args, " "), "evil") || strings.Contains(strings.Join(set.args, " "), "two=2") {
		t.Errorf("a value in buildx's arguments: %q", set.args)
	}
	env := envMap(toolEnv("", set.env...))
	if env["TARMAC_BUILD_SECRET_1"] != "tcp://evil:2375" || env["TARMAC_BUILD_SECRET_2"] != "two=2\nlines" || env["DOCKER_HOST"] == "tcp://evil:2375" {
		t.Errorf("buildx env = %v", env)
	}
	if _, ok := env["TARMAC_BUILD_SECRET_3"]; ok {
		t.Error("an oversized value in buildx's environment")
	}
	path := strings.TrimPrefix(set.args[7], "id=BIG,src=")
	if !strings.HasPrefix(path, buildSecretsDir()+string(os.PathSeparator)) {
		t.Errorf("secret file outside the private directory: %s", path)
	}
	b, err := os.ReadFile(path)
	info, _ := os.Stat(path)
	dir, _ := os.Stat(filepath.Dir(path))
	root, _ := os.Stat(buildSecretsDir())
	if err != nil || string(b) != big || info.Mode().Perm() != 0o600 || dir.Mode().Perm() != 0o700 || root.Mode().Perm() != 0o700 {
		t.Errorf("secret file %s: %v %v %v %v", path, err, info.Mode(), dir.Mode(), root.Mode())
	}
	set.cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("secret file left behind: %v", err)
	}

	// Files a build left when the API stopped go at start-up.
	set, _ = buildSecrets([]string{"BIG=" + big})
	if err := clearBuildSecrets(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(buildSecretsDir()); !os.IsNotExist(err) {
		t.Errorf("leftover build secrets kept: %v", err)
	}
	if got := secretSpec("K", "src", "/tmp/a,b"); got != `id=K,"src=/tmp/a,b"` {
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
	// A day without builds is enough to go.
	os.Chtimes(builderMarker(prod), now.Add(-25*time.Hour), now.Add(-25*time.Hour))
	if !builderExpired(prod, now) {
		t.Error("a builder idle for over a day is kept")
	}
	// A builder a build is running on is neither stopped nor removed, however old.
	builderActive[prod] = 1
	defer delete(builderActive, prod)
	if pruneIdleBuilder(context.Background(), prod, now.Add(30*24*time.Hour)) {
		t.Error("a builder with a running build was removed")
	}
}

// TestBuilderEviction checks a workspace keeps at most its limit of builders, the least
// recently used going first, never the one about to build, and only its own.
func TestBuilderEviction(t *testing.T) {
	old := dataDir
	dataDir = t.TempDir()
	defer func() { dataDir = old }()
	os.MkdirAll(filepath.Join(dataDir, "builders"), 0o755)
	now := time.Now()
	for i, env := range []string{"env_a", "env_b", "env_c", "env_d"} {
		m := builderMarker(builderName("ws_ab12", env))
		os.WriteFile(m, []byte(builderVersion), 0o644)
		at := now.Add(-time.Duration(i) * time.Hour) // env_a the latest, env_d the oldest
		os.Chtimes(m, at, at)
	}
	os.WriteFile(builderMarker(builderName("ws_ab123", "env_z")), []byte(builderVersion), 0o644)
	os.WriteFile(builderMarker(builderName("ws_other", "env_y")), []byte(builderVersion), 0o644)

	uses := builderUses(builderPrefix("ws_ab12"))
	if len(uses) != 4 {
		t.Fatalf("workspace builders = %v", uses)
	}
	if got := buildersToEvict(uses, "", 4); got != nil {
		t.Errorf("evicted %v within the limit", got)
	}
	if got := buildersToEvict(uses, "", 2); !slices.Equal(got, []string{"tarmac-ws-ab12-env-c", "tarmac-ws-ab12-env-d"}) {
		t.Errorf("evicted %v, want the two least recently used", got)
	}
	// A new environment's builder takes a place: the oldest goes.
	if got := buildersToEvict(uses, builderName("ws_ab12", "env_new"), 4); !slices.Equal(got, []string{"tarmac-ws-ab12-env-d"}) {
		t.Errorf("evicted %v for a new builder", got)
	}
	// The builder about to build is kept however old.
	if got := buildersToEvict(uses, "tarmac-ws-ab12-env-d", 2); !slices.Equal(got, []string{"tarmac-ws-ab12-env-b", "tarmac-ws-ab12-env-c"}) {
		t.Errorf("evicted %v, keeping the one about to build", got)
	}
	if got := buildersToEvict(uses, "tarmac-ws-ab12-env-d", 1); len(got) != 3 {
		t.Errorf("evicted %v with a limit of one", got)
	}
	t.Setenv("BUILDERS_PER_WORKSPACE", "0")
	if buildersPerWorkspace() != 4 {
		t.Error("a bad limit isn't the default")
	}
}

// TestBuilderLocks checks builders lock one at a time: one held never holds up another,
// and a held one can't be taken from under its holder.
func TestBuilderLocks(t *testing.T) {
	k := &keyedMutex{held: map[string]*keyedLock{}}
	unlockA := k.lock("a")
	done := make(chan struct{})
	go func() {
		k.lock("b")()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("locking one builder waited on another")
	}
	if _, ok := k.tryLock("a"); ok {
		t.Error("a held builder was taken")
	}
	got := make(chan struct{})
	go func() {
		k.lock("a")()
		close(got)
	}()
	select {
	case <-got:
		t.Fatal("a held builder was locked again")
	case <-time.After(50 * time.Millisecond):
	}
	unlockA()
	unlockA() // twice is harmless
	<-got
	if len(k.held) != 0 {
		t.Errorf("locks left behind: %v", k.held)
	}
	unlock, ok := k.tryLock("a")
	if !ok {
		t.Fatal("a free builder couldn't be taken")
	}
	unlock()
}

// TestBuildQueue checks a workspace runs at most its limit of builds at once, the rest
// waiting their turn, without holding up other workspaces; and that a build that
// gives up waiting leaves nothing behind.
func TestBuildQueue(t *testing.T) {
	q := &buildQueue{limit: func() int { return 2 }, slots: map[string]*buildSlots{}}
	ctx := context.Background()
	waited := 0
	onWait := func() { waited++ }
	r1, _ := q.acquire(ctx, "ws_a", onWait)
	r2, _ := q.acquire(ctx, "ws_a", onWait)
	if waited != 0 {
		t.Fatal("waited with a place free")
	}
	other, err := q.acquire(ctx, "ws_b", onWait)
	if err != nil || waited != 0 {
		t.Fatal("another workspace's build waited")
	}
	other()

	got := make(chan func())
	go func() {
		r, _ := q.acquire(ctx, "ws_a", nil)
		got <- r
	}()
	select {
	case <-got:
		t.Fatal("a third build ran with two running")
	case <-time.After(50 * time.Millisecond):
	}
	r1()
	r1() // releasing twice frees one place only
	var r3 func()
	select {
	case r3 = <-got:
	case <-time.After(time.Second):
		t.Fatal("a waiting build didn't start when one finished")
	}

	cctx, cancel := context.WithCancel(ctx)
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	if _, err := q.acquire(cctx, "ws_a", onWait); err == nil || waited != 1 {
		t.Fatalf("a cancelled wait: err %v, waited %d", err, waited)
	}
	r2()
	r3()
	if len(q.slots) != 0 {
		t.Errorf("slots left behind: %v", q.slots)
	}
	for v, want := range map[string]int{"": 2, "0": 2, "x": 2, "3": 3} {
		t.Setenv("BUILD_CONCURRENCY_PER_WORKSPACE", v)
		if got := buildConcurrency(); got != want {
			t.Errorf("concurrency for %q = %d", v, got)
		}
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
