// Tests for the backing services' credential check (service_credentials.go) and the
// rule for pulling an image a node lacks (runtime_containers.go).

package main

import (
	"strings"
	"testing"
)

// TestServiceCredentialProblems checks the old shipped settings are each refused, and
// generated ones pass.
func TestServiceCredentialProblems(t *testing.T) {
	good := map[string]string{
		"DATABASE_URL":      "postgres://tarmac:9f8e7d@localhost:5432/tarmac",
		"NATS_URL":          "nats://tarmac:a1b2c3@localhost:4222",
		"CLICKHOUSE_URL":    "http://tarmac:d4e5f6@localhost:8123/?database=tarmac",
		"VALKEY_URL":        "redis://:0a0b0c@localhost:6379",
		"REGISTRY_PASSWORD": "1d2e3f",
	}
	getenv := func(over map[string]string) func(string) string {
		return func(k string) string {
			if v, ok := over[k]; ok {
				return v
			}
			return good[k]
		}
	}
	if p := serviceCredentialProblems(getenv(nil)); len(p) != 0 {
		t.Errorf("generated settings refused: %v", p)
	}
	for _, c := range []struct{ key, value string }{
		{"DATABASE_URL", "postgres://tarmac:tarmac@localhost:5432/tarmac"},
		{"DATABASE_URL", ""}, // the default
		{"DATABASE_URL", "host=localhost user=tarmac dbname=tarmac"},
		{"NATS_URL", "nats://localhost:4222"},
		{"NATS_URL", ""},
		{"NATS_URL", "nats://tarmac:a1b2c3@one:4222,nats://two:4222"},
		{"NATS_URL", "nats://tarmac@localhost:4222"}, // the old password as a token
		{"CLICKHOUSE_URL", "http://tarmac:tarmac@localhost:8123/?database=tarmac"},
		{"CLICKHOUSE_URL", ""},
		{"VALKEY_URL", "redis://localhost:6379"},
		{"REGISTRY_PASSWORD", ""},
	} {
		p := serviceCredentialProblems(getenv(map[string]string{c.key: c.value}))
		if len(p) != 1 || !strings.Contains(p[0], c.key) {
			t.Errorf("%s=%q: problems %v; want one about %s", c.key, c.value, p, c.key)
		}
	}
	for k, v := range map[string]string{
		"DATABASE_URL": "host=localhost user=tarmac password=9f8e7d dbname=tarmac",
		"NATS_URL":     "nats://s3cr3ttoken@localhost:4222",
		"VALKEY_URL":   "", // the platform doesn't use it
	} {
		if p := serviceCredentialProblems(getenv(map[string]string{k: v})); len(p) != 0 {
			t.Errorf("%s=%q refused: %v", k, v, p)
		}
	}
}

// TestInsecureServicesAllowed checks only an explicit true opts in.
func TestInsecureServicesAllowed(t *testing.T) {
	for v, want := range map[string]bool{"true": true, "TRUE": true, "": false, "1": false, "false": false} {
		if got := insecureServicesAllowed(func(string) string { return v }); got != want {
			t.Errorf("PLATFORM_ALLOW_INSECURE=%q: %v; want %v", v, got, want)
		}
	}
}

// TestPullsWhenMissing checks a node never pulls an image the platform built, or one
// naming its repository or registry, in place of one it lacks; public images it may.
func TestPullsWhenMissing(t *testing.T) {
	old := fleet.cfg.Relay.Registry
	fleet.cfg.Relay.Registry = "192.168.64.1:15050"
	t.Cleanup(func() { fleet.cfg.Relay.Registry = old })
	for _, img := range []string{"tarmac/ws_0a1b2c3d4e/svc_0a1b2c3d4e:dep_1122334455", "docker.io/tarmac/ws_0a1b/svc_0a1b:dep_1",
		"127.0.0.1:5050/tarmac/ws_0a1b/svc_0a1b:dep_1", "localhost:5050/acme/web:1", "192.168.64.1:15050/acme/web:1", "3f2a"} {
		if pullsWhenMissing(img) {
			t.Errorf("pullsWhenMissing(%q) = true", img)
		}
	}
	for _, img := range []string{"postgres:18", "docker.io/library/nginx:1.27", "ghcr.io/acme/web:1.4"} {
		if !pullsWhenMissing(img) {
			t.Errorf("pullsWhenMissing(%q) = false", img)
		}
	}
}
