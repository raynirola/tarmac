//go:build e2e

// The suite's harness: building the CLI, the project under test, running the
// CLI and calling the API against it, reaching apps through the edge router,
// and watching the process list for secrets. The tests are in platform_test.go
// and postgres_test.go.

package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The platform under test, and what TestMain sets up before the tests run.
var (
	apiURL  = envOr("TARMAC_API_URL", "http://localhost:8080")
	edge    = envOr("E2E_EDGE", "127.0.0.1:80")
	cliPath string // built once, in TestMain
	repo    string // the repository's root, for examples/
)

// envOr is the environment variable key, or fallback when it's unset or empty.
func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// TestMain builds the CLI from this checkout into a temporary directory, runs
// the tests, and removes it. It exits 1 if the CLI doesn't build.
func TestMain(m *testing.M) {
	_, file, _, _ := runtime.Caller(0)
	repo = filepath.Dir(filepath.Dir(file))
	dir, err := os.MkdirTemp("", "tarmac-e2e-")
	if err != nil {
		panic(err)
	}
	cliPath = filepath.Join(dir, "tarmac")
	build := exec.Command("go", "build", "-o", cliPath, "./cli")
	build.Dir, build.Stdout, build.Stderr = repo, os.Stderr, os.Stderr
	if err := build.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "building the CLI:", err)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// only says whether a part of the suite runs: all of them, or those in E2E_ONLY.
func only(part string) bool {
	parts := os.Getenv("E2E_ONLY")
	return parts == "" || slices.Contains(strings.Split(parts, ","), part)
}

// --- the project under test

// env is the project under test, as seen by one test: the CLI and API calls
// through it fail that test.
type env struct {
	t       *testing.T
	project string
	token   string
	secrets *secretWatch
}

// newEnv creates a project with a random name (e2e-xxxxxx), deleted when t ends
// unless E2E_KEEP is set, and starts the secrets watch. It fails t if there's
// no API or no token.
func newEnv(t *testing.T) *env {
	t.Helper()
	b := make([]byte, 3)
	rand.Read(b)
	e := &env{t: t, project: "e2e-" + hex.EncodeToString(b), token: token(t)}
	if _, err := http.Get(apiURL + "/healthz"); err != nil {
		t.Fatalf("no tarmac API at %s (is just dev running?): %v", apiURL, err)
	}
	e.cli("project", "create", e.project)
	t.Cleanup(func() {
		if os.Getenv("E2E_KEEP") != "" {
			t.Logf("kept project %s (E2E_KEEP)", e.project)
			return
		}
		if out, err := e.run("", "project", "delete", e.project, "--yes"); err != nil {
			t.Logf("deleting %s: %v\n%s", e.project, err, out)
		}
	})
	e.secrets = watchSecrets(t)
	return e
}

// token is the API token the suite uses, and passes to the CLI: TARMAC_TOKEN, else a
// sign-in of its own as E2E_EMAIL (signin_test.go), else the one tarmac login stored.
// It fails t if there's none.
func token(t *testing.T) string {
	if tok := os.Getenv("TARMAC_TOKEN"); tok != "" {
		return tok
	}
	if os.Getenv("E2E_EMAIL") != "" && os.Getenv("E2E_PASSWORD") != "" {
		return signInToken(t)
	}
	home, _ := os.UserHomeDir()
	b, err := os.ReadFile(filepath.Join(home, ".config", "tarmac", "credentials.json"))
	if err != nil {
		t.Fatalf("sign in first (tarmac login), or set TARMAC_TOKEN: %v", err)
	}
	var c struct{ Token string }
	json.Unmarshal(b, &c)
	return c.Token
}

// on is the env for a subtest, so its failures are its own (a subtest can't fail its
// parent with FailNow).
func (e *env) on(t *testing.T) *env {
	c := *e
	c.t = t
	return &c
}

// cli runs the tarmac CLI against the project and fails the test if it fails.
func (e *env) cli(args ...string) string {
	e.t.Helper()
	return e.cliIn("", args...)
}

// cliIn runs the CLI in dir (for tarmac deploy from a folder).
func (e *env) cliIn(dir string, args ...string) string {
	e.t.Helper()
	out, err := e.run(dir, args...)
	if err != nil {
		e.t.Fatalf("tarmac %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// run runs the CLI in dir and returns its combined output and error, without
// failing the test.
func (e *env) run(dir string, args ...string) (string, error) {
	return e.runInput(dir, "", args...)
}

// cliInput runs the CLI with input on its stdin.
func (e *env) cliInput(input string, args ...string) string {
	e.t.Helper()
	out, err := e.runInput("", input, args...)
	if err != nil {
		e.t.Fatalf("tarmac %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// runInput runs the CLI in dir (the temp dir for "") with input on its stdin,
// adding -p for the project unless the command names one, and returns its
// combined output and error. A run is killed after 10 minutes.
func (e *env) runInput(dir, input string, args ...string) (string, error) {
	if args[0] != "project" && !slices.Contains(args, "-p") { // before any "--": what follows is a command
		at := len(args)
		if i := slices.Index(args, "--"); i >= 0 {
			at = i
		}
		args = slices.Insert(slices.Clone(args), at, "-p", e.project)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, cliPath, args...)
	cmd.Dir = cmp(dir, os.TempDir())
	cmd.Env = append(os.Environ(), "TARMAC_API_URL="+apiURL, "TARMAC_TOKEN="+e.token, "NO_COLOR=1")
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// cmp is a, or b when a is empty.
func cmp(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// shell runs a command inside a service (its first replica) and returns its output.
func (e *env) shell(service, command string) string {
	e.t.Helper()
	return e.cli("shell", "-s", service, "--", command)
}

// --- the API

// svcPath is the API path of a service in the project's production environment.
func (e *env) svcPath(service string) string {
	return "/v1/projects/" + e.project + "/environments/production/services/" + service
}

// api calls the API with the token, sending body (if non-nil) as JSON and
// decoding the response into out (if non-nil). A status of 300 or more is an
// error with the response body.
func (e *env) api(method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, apiURL+path, r)
	req.Header.Set("Authorization", "Bearer "+e.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, bytes.TrimSpace(b))
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

// mustAPI is api, failing the test on an error.
func (e *env) mustAPI(method, path string, body, out any) {
	e.t.Helper()
	if err := e.api(method, path, body, out); err != nil {
		e.t.Fatal(err)
	}
}

// service is the part of a service the suite checks, as the API reports it.
type service struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Status      string   `json:"status"`
	Error       string   `json:"error"`
	URL         string   `json:"url"`
	Replicas    int      `json:"replicas"`
	MaxReplicas int      `json:"max_replicas"`
	MinReplicas int      `json:"min_replicas"`
	RunsOn      []string `json:"runs_on"`
	Live        *struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	} `json:"live"`
}

// service fetches a service of the project, failing the test if it can't.
func (e *env) service(name string) service {
	e.t.Helper()
	var s service
	e.mustAPI("GET", e.svcPath(name), nil, &s)
	return s
}

// createEngine starts provisioning a database (or cache, queue, bucket) and returns at once.
// pg and cache add their variables to the environment as references; the others don't.
func (e *env) createEngine(engine, name string) {
	e.t.Helper()
	req := map[string]any{"engine": engine, "name": name}
	if name != "pg" && name != "cache" {
		// Engines that offer the same keys (DATABASE_URL, REDIS_URL...) would race for
		// the environment's; only pg and cache add theirs, for the source deploy.
		req["env_variables"] = []string{}
	}
	e.mustAPI("POST", "/v1/projects/"+e.project+"/environments/production/services", req, nil)
}

// waitReady waits for an engine-backed service to be ready.
func (e *env) waitReady(name string, timeout time.Duration) service {
	e.t.Helper()
	var s service
	ok := eventually(timeout, 3*time.Second, func() bool {
		s = e.service(name)
		return s.Status == "ready" || s.Status == "failed"
	})
	if !ok || s.Status != "ready" {
		e.t.Fatalf("%s isn't ready after %s: %s %s", name, timeout, s.Status, s.Error)
	}
	return s
}

// chaos kills the SSH tunnel to the nodes every interval (E2E_CHAOS=1), the way a flaky
// network does, until stop is closed: the platform should wait it out, not fail.
func chaos(t *testing.T, interval time.Duration, stop <-chan struct{}) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
			if err := exec.Command("pkill", "-f", "ssh .*var/nodes/.*\\.sock").Run(); err == nil {
				t.Log("chaos: dropped the tunnel to the nodes")
			}
		}
	}
}

// connectionPassword is a database's password, from its connection URL.
func (e *env) connectionPassword(name string) string {
	e.t.Helper()
	var c struct{ URL string }
	e.mustAPI("GET", e.svcPath(name)+"/connection", nil, &c)
	u, err := url.Parse(c.URL)
	if err != nil || u.User == nil {
		return ""
	}
	p, _ := u.User.Password()
	return p
}

// get fetches an app's page through the edge router, as a browser on this machine would.
func get(appURL string) (int, string, error) {
	u, err := url.Parse(appURL)
	if err != nil {
		return 0, "", err
	}
	client := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, edge)
		},
	}}
	u.Scheme = "http"
	resp, err := client.Get(u.String())
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), nil
}

// eventually polls check until it's true or timeout passes.
func eventually(timeout, every time.Duration, check func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if check() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(every)
	}
}

// --- secrets in the process list

// secretWatch samples this machine's process list while the suite runs and records any
// process whose arguments contain a secret the suite knows about (variables it set,
// database passwords). With the API elsewhere there's nothing to see, so it's off.
type secretWatch struct {
	mu      sync.Mutex
	secrets []string
	hits    map[string]string // secret → a process line that showed it
	stop    chan struct{}
	done    chan struct{}
	on      bool
	canary  string // a fake secret put in a process's arguments on purpose: it must be seen
}

// watchSecrets starts sampling the process list every 50ms, with a canary
// process to prove the watch sees arguments, when the API is on this machine;
// otherwise the watch is off. check stops it.
func watchSecrets(t *testing.T) *secretWatch {
	w := &secretWatch{hits: map[string]string{}, stop: make(chan struct{}), done: make(chan struct{})}
	host := strings.TrimPrefix(strings.TrimPrefix(apiURL, "http://"), "https://")
	w.on = strings.HasPrefix(host, "localhost") || strings.HasPrefix(host, "127.0.0.1")
	if !w.on {
		close(w.done)
		return w
	}
	b := make([]byte, 8)
	rand.Read(b)
	w.canary = "e2e-canary-" + hex.EncodeToString(b)
	w.secrets = append(w.secrets, w.canary)
	go func() {
		defer close(w.done)
		// The canary: a process with the fake secret in its arguments, so a watch that
		// sees nothing (a ps that changed its output, say) fails instead of passing.
		canary := exec.Command("sh", "-c", "sleep 2; true", w.canary) // "; true": sh stays, with its arguments
		canary.Start()
		go canary.Wait()
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-w.stop:
				return
			case <-tick.C:
			}
			out, err := exec.Command("ps", "-axww", "-o", "args").Output()
			if err != nil {
				continue
			}
			w.mu.Lock()
			for _, line := range strings.Split(string(out), "\n") {
				for _, s := range w.secrets {
					if strings.Contains(line, s) {
						if _, seen := w.hits[s]; !seen {
							w.hits[s] = line
						}
					}
				}
			}
			w.mu.Unlock()
		}
	}()
	return w
}

// add makes the watch look for a secret; short ones would match by chance.
func (w *secretWatch) add(s string) {
	if len(s) < 8 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !slices.Contains(w.secrets, s) {
		w.secrets = append(w.secrets, s)
	}
}

// check stops the watch and fails the test for each secret seen in a process's arguments.
func (w *secretWatch) check(t *testing.T) {
	t.Helper()
	if !w.on {
		t.Log("secrets: not checked (the API isn't on this machine)")
		return
	}
	close(w.stop)
	<-w.done
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.hits[w.canary]; !ok {
		t.Error("secrets: the watch never saw its canary process, so it can't vouch for anything")
	}
	delete(w.hits, w.canary)
	for s, line := range w.hits {
		t.Errorf("a secret was in a process's arguments: %s", strings.ReplaceAll(line, s, "<secret>"))
	}
	t.Logf("secrets: %d watched, %d seen in the process list (and the canary was)", len(w.secrets)-1, len(w.hits))
}
