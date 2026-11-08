// Tests across features: the OpenAPI document against the routes, autoscaling, image
// references, scaling settings, connection pooling and sleeping apps' routes.

package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"tarmac/api/engines"
)

// update makes TestOpenAPIFile rewrite docs/openapi.json instead of checking it.
var update = flag.Bool("update", false, "rewrite docs/openapi.json")

// allRoutes is every route pattern registerRoutes adds, in order.
func allRoutes() []string {
	s := &server{}
	rt := &router{mux: http.NewServeMux(), s: s}
	s.registerRoutes(rt)
	return rt.patterns
}

// TestOpenAPIDocsMatchRoutes checks that apiDocs only describes real routes, that
// every API route is an operation with a unique ID, and that schemas keep secrets out.
func TestOpenAPIDocsMatchRoutes(t *testing.T) {
	routes := allRoutes()
	for p := range apiDocs {
		if !slices.Contains(routes, p) {
			t.Errorf("apiDocs describes %q, which isn't a route", p)
		}
	}
	spec := openAPISpec(routes)
	ids := map[string]string{}
	count := 0
	for path, ops := range spec["paths"].(map[string]map[string]any) {
		for method, op := range ops {
			count++
			id := op.(map[string]any)["operationId"].(string)
			if prev, dup := ids[id]; dup {
				t.Errorf("operationId %s is used by %s and %s %s", id, prev, method, path)
			}
			ids[id] = method + " " + path
		}
	}
	v1 := 0
	for _, p := range routes {
		if _, path, _ := strings.Cut(p, " "); strings.HasPrefix(path, "/v1/") || path == "/healthz" {
			v1++
		}
	}
	if count != v1 {
		t.Errorf("the document has %d operations for %d API routes", count, v1)
	}
	schemas := spec["components"].(map[string]any)["schemas"].(map[string]any)
	svc, _ := json.Marshal(schemas["Service"])
	for _, field := range []string{`"max_replicas"`, `"sleep_after_s"`, `"port"`} {
		if !bytes.Contains(svc, []byte(field)) {
			t.Errorf("the Service schema lacks %s", field)
		}
	}
	if bytes.Contains(svc, []byte(`"Credentials"`)) || bytes.Contains(svc, []byte(`"credentials"`)) {
		t.Error("credentials (json:\"-\") must stay out of the document")
	}
}

// TestOpenAPIFile checks that docs/openapi.json, which SDK generators read, is up to
// date; CI fails if it's stale.
func TestOpenAPIFile(t *testing.T) {
	b, err := json.MarshalIndent(openAPISpec(allRoutes()), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, '\n')
	path := filepath.Join("..", "..", "docs", "openapi.json")
	if *update {
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	have, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(have, b) {
		t.Fatalf("docs/openapi.json is out of date: go test ./services/api -run TestOpenAPIFile -update")
	}
}

// TestDesiredReplicas checks the autoscaler's replica counts for CPU and request load.
func TestDesiredReplicas(t *testing.T) {
	svc := Service{Type: typeApp, MinReplicas: 1, MaxReplicas: 5} // 1 core limit, 70% target
	for _, c := range []struct {
		name    string
		current int
		load    loadSample
		want    int
	}{
		{"no data keeps the count", 2, loadSample{}, 2},
		{"busy doubles", 2, loadSample{cpuPct: 140, ok: true}, 4},
		{"capped at max", 3, loadSample{cpuPct: 300, ok: true}, 5},
		{"idle drops to min", 4, loadSample{cpuPct: 1, ok: true}, 1},
		{"at target stays", 3, loadSample{cpuPct: 70, ok: true}, 3},
	} {
		if got := desiredReplicas(svc, c.current, c.load); got != c.want {
			t.Errorf("%s: desiredReplicas = %d, want %d", c.name, got, c.want)
		}
	}
	svc.TargetRPS = 50
	if got := desiredReplicas(svc, 1, loadSample{cpuPct: 5, rps: 180, ok: true}); got != 4 {
		t.Errorf("180 req/s at 50 per replica needs 4, got %d", got)
	}
	half := Service{Type: typeWorker, MaxReplicas: 4, CPULimit: 0.5}
	if got := desiredReplicas(half, 1, loadSample{cpuPct: 70, ok: true}); got != 2 {
		t.Errorf("70%% of one core is 140%% of a half-core limit: want 2, got %d", got)
	}
}

// TestImageRef checks which image references are accepted, and which are the
// platform's own builds.
func TestImageRef(t *testing.T) {
	for ref, ok := range map[string]bool{
		"nginx": true, "nginx:1.27": true, "ghcr.io/acme/web:1.4": true, "localhost:5050/x/y:z": true,
		"nginx@sha256:" + strings.Repeat("a", 64): true,
		"Nginx": false, "nginx:": false, "-x": false, "a b": false, "nginx;rm -rf /": false,
	} {
		if imageRef.MatchString(ref) != ok {
			t.Errorf("imageRef(%q) = %v, want %v", ref, !ok, ok)
		}
	}
	if !builtHere("tarmac/ws_1/svc_x:abc") || builtHere("nginx") {
		t.Error("builtHere should tell the platform's builds from registry images")
	}
}

// TestCheckScaling checks the validation of port, autoscaling and sleep settings.
func TestCheckScaling(t *testing.T) {
	app, worker := Service{Type: typeApp}, Service{Type: typeWorker}
	i := func(n int) *int { return &n }
	for _, c := range []struct {
		svc Service
		set serviceSettings
		ok  bool
	}{
		{app, serviceSettings{Port: i(80)}, true},
		{worker, serviceSettings{Port: i(80)}, false},
		{app, serviceSettings{MinReplicas: i(2), MaxReplicas: i(5)}, true},
		{app, serviceSettings{MinReplicas: i(6), MaxReplicas: i(5)}, false},
		{app, serviceSettings{MaxReplicas: i(maxReplicas + 1)}, false},
		{worker, serviceSettings{MaxReplicas: i(3), TargetRPS: i(10)}, false},
		{app, serviceSettings{SleepAfter: i(600)}, true},
		{app, serviceSettings{SleepAfter: i(5)}, false},
		{worker, serviceSettings{SleepAfter: i(600)}, false},
		{app, serviceSettings{MaxReplicas: i(0)}, true}, // turning it off
	} {
		if err := checkScaling(c.svc, c.set); (err == nil) != c.ok {
			t.Errorf("checkScaling(%s, %+v) = %v, want ok=%v", c.svc.Type, c.set, err, c.ok)
		}
	}
}

// TestPoolerSettingsStayOutOfPostgres checks that pooler settings aren't applied to
// Postgres, and that linked services get the pooler's URL and the direct one.
func TestPoolerSettingsStayOutOfPostgres(t *testing.T) {
	e, _ := engines.Get("postgres")
	conf := e.(engines.Configurable)
	s := engines.Effective(e, map[string]string{"pooling": "on"})
	for _, cmd := range conf.ApplyCommands(engines.Credentials{"user": "u", "database": "d"}, s) {
		if line := strings.Join(cmd, " "); strings.Contains(line, "pool") {
			t.Errorf("a pooler setting reached Postgres: %s", line)
		}
	}
	if !poolingOn(Service{Engine: "postgres", SettingOverrides: map[string]string{"pooling": "on"}}) || poolingOn(Service{Engine: "postgres"}) {
		t.Error("pooling should follow the setting, off by default")
	}
	env := engineEnv(Service{Name: "db", Engine: "postgres", Version: "18", SettingOverrides: map[string]string{"pooling": "on"},
		Credentials: engines.Credentials{"user": "u", "password": "p", "database": "d"}})
	if !strings.Contains(env["DATABASE_POOL_URL"], "@db-pooler:5432/") || !strings.Contains(env["DATABASE_URL"], "@db:5432/") {
		t.Errorf("services should be offered the pooler and keep the direct URL: %v / %v", env["DATABASE_POOL_URL"], env["DATABASE_URL"])
	}
}

// TestRouteCarriesSleep checks that a sleeping app's route keeps its targets and says
// it's asleep.
func TestRouteCarriesSleep(t *testing.T) {
	b := routeValue(Service{ID: "svc_a", Sleeping: true}, Deployment{ID: "d1", Instances: []Instance{{Container: "c", HostPort: 21000}}})
	var r route
	json.Unmarshal(b, &r)
	if !r.Sleeping || len(r.Targets) != 1 {
		t.Errorf("a sleeping app's route keeps its targets and says it's asleep: %s", b)
	}
}
