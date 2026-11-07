//go:build e2e

// TestPlatform and its parts: deploying an image and source, every database
// engine, volumes and scaling. The Postgres-only part is in postgres_test.go,
// the harness in harness_test.go.

package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// engines are the ones provisioned; backups are only for those that have them.
var engines = []struct {
	engine, name string
	backups      bool
	rotates      bool // password rotation
}{
	{"postgres", "pg", true, true},
	{"mysql", "mysql", true, true},
	{"mongodb", "mongo", true, true},
	{"valkey", "cache", true, true},
	{"redis", "redis", true, true},
	{"rabbitmq", "queue", false, false},
	{"seaweedfs", "bucket", false, false},
}

// TestPlatform runs the whole platform through its paces in one project. Parts run in
// order (later ones use what earlier ones made); databases provision in the background
// from the start, since they take the longest.
func TestPlatform(t *testing.T) {
	e := newEnv(t)
	t.Logf("project %s on %s", e.project, apiURL)
	if envOr("E2E_CHAOS", "") != "" {
		stop := make(chan struct{})
		defer close(stop)
		go chaos(t, 2*time.Minute, stop)
	}

	if only("databases") || only("source") {
		for _, db := range engines {
			if only("databases") || db.name == "pg" || db.name == "cache" {
				e.createEngine(db.engine, db.name)
			}
		}
	}

	if only("deploy") || only("volumes") || only("scaling") {
		t.Run("deploy an image with a volume and a multi-line secret", func(t *testing.T) { testImageDeploy(t, e) })
	}
	if only("source") {
		t.Run("build from source using the environment's database references", func(t *testing.T) { testSourceDeploy(t, e) })
	}
	if only("databases") {
		t.Run("every engine: ready, backups, restore, rotation", func(t *testing.T) { testDatabases(t, e) })
	}
	if only("postgres") {
		t.Run("postgres: upgrade, replicas, pooler, point-in-time", func(t *testing.T) { testPostgres(t, e) })
	}
	if only("volumes") {
		t.Run("volume usage and volume.full", func(t *testing.T) { testVolumes(t, e) })
	}
	if only("scaling") {
		t.Run("scaling", func(t *testing.T) { testScaling(t, e) })
	}
	t.Run("no secrets in the process list", func(t *testing.T) { e.secrets.check(t) })
}

// multiline is a variable value with newlines, shaped like a private key.
const multiline = "-----BEGIN KEY-----\nline two of the key\n-----END KEY-----"

// testImageDeploy deploys nginx as "web" with a volume and two variables (one
// multi-line), and checks it serves through the edge and gets the values intact.
// Later parts use web and its volume.
func testImageDeploy(t *testing.T, e *env) {
	e = e.on(t)
	e.cli("service", "create", "web")
	e.cli("config", "set", "port", "80", "-s", "web")
	secret := "plain-e2e-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	e.secrets.add(secret)
	e.secrets.add("line two of the key")
	e.mustAPI("PATCH", e.svcPath("web")+"/variables", map[string]any{"set": map[string]string{"PLAIN": secret, "PRIVATE_KEY": multiline}}, nil)
	e.cli("volume", "add", "/usr/share/nginx/html/files", "--size", "0.1", "-s", "web")
	out := e.cli("deploy", "--image", "nginx:1.27-alpine", "-s", "web")
	if !strings.Contains(out, "is live") {
		t.Fatalf("deploy didn't go live:\n%s", out)
	}
	s := e.service("web")
	if s.Live == nil || s.URL == "" {
		t.Fatalf("web isn't live with a URL: %+v", s)
	}
	if !eventually(30*time.Second, time.Second, func() bool {
		code, body, err := get(s.URL)
		return err == nil && code == 200 && strings.Contains(body, "nginx")
	}) {
		code, body, err := get(s.URL)
		t.Fatalf("GET %s through the edge: %d %v %.200s", s.URL, code, err, body)
	}
	if got := strings.TrimRight(e.shell("web", "printenv PRIVATE_KEY"), "\n"); got != multiline {
		t.Errorf("the multi-line variable arrived as %q", got)
	}
	if got := strings.TrimSpace(e.shell("web", "printenv PLAIN")); got != secret {
		t.Errorf("PLAIN arrived as %q", got)
	}
}

// testSourceDeploy builds examples/node-db from source, with the pg and cache
// variables the environment got as references and one set from stdin, and checks it reaches both
// databases, its log has a build then a deploy, and the variable arrives.
func testSourceDeploy(t *testing.T, e *env) {
	e = e.on(t)
	e.cli("service", "create", "node-db")
	e.waitReady("pg", 5*time.Minute)
	e.waitReady("cache", 5*time.Minute)
	secret := "build-e2e-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	e.secrets.add(secret)
	// On stdin: "tarmac vars set KEY=value" would put the value in the CLI's arguments,
	// which the process-list check would catch.
	e.cliInput(secret+"\n", "vars", "set", "BUILD_SECRET", "-s", "node-db")

	out := e.cliIn(filepath.Join(repo, "examples", "node-db"), "deploy", "-s", "node-db")
	if !strings.Contains(out, "is live") {
		t.Fatalf("deploy didn't go live:\n%s", out)
	}
	s := e.service("node-db")
	var body string
	if !eventually(30*time.Second, 2*time.Second, func() bool {
		var code int
		code, body, _ = get(s.URL)
		return code == 200 && strings.Contains(body, "visits stored") && strings.Contains(body, "Redis: counter is")
	}) {
		t.Fatalf("node-db doesn't reach its databases: %.300s", body)
	}

	// The log splits into build and deploy at "==> deploying", after the build.
	log := e.deploymentLog(s.Live.ID)
	build, deploy := strings.Index(log, "==> building image"), strings.Index(log, "==> deploying ")
	if build < 0 || deploy < build {
		t.Errorf("the log has no build followed by \"==> deploying\" (build at %d, deploy at %d)", build, deploy)
	}
	if got := strings.TrimSpace(e.shell("node-db", "printenv BUILD_SECRET")); got != secret {
		t.Errorf("BUILD_SECRET arrived as %q", got)
	}
}

// deploymentLog is a deployment's build and deploy log, whether the API answers
// with JSON or plain text.
func (e *env) deploymentLog(id string) string {
	e.t.Helper()
	req, _ := http.NewRequest("GET", apiURL+"/v1/deployments/"+id+"/logs", nil)
	req.Header.Set("Authorization", "Bearer "+e.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var j struct{ Log, Chunk, Text string }
	if json.Unmarshal(b, &j) == nil && (j.Log+j.Chunk+j.Text) != "" {
		return j.Log + j.Chunk + j.Text
	}
	return string(b)
}

// testDatabases checks every engine at once, a subtest each: it's ready, its
// password isn't in its container's process arguments, and (where it has them)
// backups work before and after a password rotation, and cache restores.
func testDatabases(t *testing.T, e *env) {
	var wg sync.WaitGroup
	for _, db := range engines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t.Run(db.engine, func(t *testing.T) {
				e := e.on(t)
				e.waitReady(db.name, 6*time.Minute)
				if p := e.connectionPassword(db.name); p != "" {
					e.secrets.add(p)
				}
				e.noPasswordInContainer(db.name)
				if !db.backups {
					return
				}
				e.backup(db.name)
				if db.rotates {
					e.mustAPI("POST", e.svcPath(db.name)+"/password/rotate", nil, nil)
					e.waitReady(db.name, 3*time.Minute)
					if p := e.connectionPassword(db.name); p != "" {
						e.secrets.add(p)
					}
					e.backup(db.name) // with the new password
				}
				if db.name == "cache" {
					var backups []struct{ ID, Status string }
					e.mustAPI("GET", e.svcPath(db.name)+"/backups", nil, &backups)
					if len(backups) == 0 {
						t.Fatal("no backups to restore")
					}
					out := e.cli("db", "restore", backups[0].ID, "--yes")
					if !strings.Contains(out, "Restored") {
						t.Errorf("restore: %s", out)
					}
					e.waitReady(db.name, 2*time.Minute)
				}
			})
		}()
	}
	wg.Wait()
}

// backup backs a database up with the CLI, and fails the test unless it succeeds.
func (e *env) backup(name string) {
	e.t.Helper()
	out := e.cli("db", "backup", name)
	if !strings.Contains(out, "✓") {
		e.t.Errorf("backup of %s: %s", name, out)
	}
}

// noPasswordInContainer looks at every process in the database's container: its
// password must not be in any of their arguments (servers, health checks).
func (e *env) noPasswordInContainer(name string) {
	e.t.Helper()
	pw := e.connectionPassword(name)
	if len(pw) < 8 {
		return
	}
	out := e.shell(name, `for f in /proc/[0-9]*/cmdline; do tr '\0' ' ' < "$f"; echo; done 2>/dev/null`)
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, pw) {
			e.t.Errorf("%s: a process in its container has the password in its arguments: %s", name, strings.ReplaceAll(line, pw, "<password>"))
		}
	}
}

// testVolumes fills web's 100 MB volume to 95 MB and checks its usage is
// measured and a volume.full notification reaches a webhook on this machine.
func testVolumes(t *testing.T, e *env) {
	e = e.on(t)
	// A webhook on this machine, for volume.full.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan string, 10)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		events <- r.Header.Get("X-Tarmac-Event") + " " + string(b)
	})}
	go srv.Serve(ln)
	defer srv.Close()
	channel := e.project + "-hook"
	e.cli("notify", "add", fmt.Sprintf("http://%s/hook", ln.Addr()), "--events", "volume.full", "--name", channel)
	defer e.run("", "notify", "rm", channel)
	// Webhooks reach this machine only with WEBHOOK_ALLOW_PRIVATE=true; without it, the
	// notification can't arrive, so only the usage is checked.
	out, err := e.run("", "notify", "test", channel)
	private := err != nil && strings.Contains(out, "private address")
	if err != nil && !private {
		t.Fatalf("the test notification wasn't delivered:\n%s", out)
	}

	e.shell("web", "dd if=/dev/urandom of=/usr/share/nginx/html/files/blob bs=1M count=95 2>/dev/null")
	var used int64
	if !eventually(4*time.Minute, 5*time.Second, func() bool {
		var vols []struct {
			UsedBytes int64 `json:"used_bytes"`
		}
		e.mustAPI("GET", e.svcPath("web")+"/volumes", nil, &vols)
		used = vols[0].UsedBytes
		return used > 90_000_000
	}) {
		t.Fatalf("the volume's usage reads %d bytes after writing 95 MB", used)
	}
	if private {
		t.Skip("the platform's webhooks can't reach this machine, so volume.full wasn't checked; set WEBHOOK_ALLOW_PRIVATE=true in .env and restart just dev to check it")
	}
	timeout := time.After(4 * time.Minute)
	for {
		select {
		case ev := <-events:
			if strings.HasPrefix(ev, "test ") {
				continue // the test notification
			}
			if !strings.HasPrefix(ev, "volume.full ") || !strings.Contains(ev, "/usr/share/nginx/html/files") {
				t.Errorf("unexpected notification: %.200s", ev)
			}
			return
		case <-timeout:
			t.Error("no volume.full notification within 4 minutes")
			return
		}
	}
}

// testScaling checks that a service with a volume can't scale, that another
// scales to two replicas that both serve through the edge, and that autoscaling
// bounds can be set and turned off.
func testScaling(t *testing.T, e *env) {
	e = e.on(t)
	// web has a volume, so it runs one replica: scaling it is refused.
	if out, err := e.run("", "scale", "2", "-s", "web"); err == nil {
		t.Errorf("scaling a service with a volume should be refused:\n%s", out)
	}
	e.cli("service", "create", "hello")
	if out := e.cliIn(filepath.Join(repo, "examples", "node-hello"), "deploy", "-s", "hello"); !strings.Contains(out, "is live") {
		t.Fatalf("deploy didn't go live:\n%s", out)
	}
	e.cli("scale", "2", "-s", "hello")
	if !eventually(2*time.Minute, 3*time.Second, func() bool { return e.service("hello").Replicas == 2 }) {
		t.Fatalf("hello has %d replicas, want 2", e.service("hello").Replicas)
	}
	s := e.service("hello")
	for i := range 6 { // round robin: every request lands on a healthy replica
		if code, body, err := get(s.URL); err != nil || code != 200 || !strings.Contains(body, "Hello from Node") {
			t.Fatalf("request %d through the edge: %d %v %.120s", i+1, code, err, body)
		}
	}
	e.cli("autoscale", "--min", "1", "--max", "3", "-s", "hello")
	if s := e.service("hello"); s.MinReplicas != 1 || s.MaxReplicas != 3 {
		t.Errorf("autoscaling bounds %d..%d, want 1..3", s.MinReplicas, s.MaxReplicas)
	}
	e.cli("autoscale", "off", "-s", "hello")
	if s := e.service("hello"); s.MaxReplicas != 0 {
		t.Errorf("autoscaling still on: max %d", s.MaxReplicas)
	}
	e.cli("scale", "1", "-s", "hello")
}
