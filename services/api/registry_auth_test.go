// Tests for the registry's credentials (registry_auth.go): the platform's docker config
// holds them for every address the registry is reached at, privately, without losing
// the operator's own settings, and the registry's API calls send them.

package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// TestWithRegistryAuths checks every address gets the account, the operator's other
// accounts and settings stay, and a credentials store is bypassed for those addresses.
func TestWithRegistryAuths(t *testing.T) {
	base := map[string]any{
		"auths":               map[string]any{"ghcr.io": map[string]any{"auth": "x"}},
		"credsStore":          "osxkeychain",
		"cliPluginsExtraDirs": []any{"/opt/homebrew/lib/docker/cli-plugins"},
	}
	addrs := []string{"127.0.0.1:5050", "127.0.0.1:15051", "192.168.64.1:15050"}
	cfg := withRegistryAuths(base, "tarmac", "s3cret", addrs)
	auths := cfg["auths"].(map[string]any)
	want := base64.StdEncoding.EncodeToString([]byte("tarmac:s3cret"))
	for _, a := range addrs {
		if got := auths[a].(map[string]any)["auth"]; got != want {
			t.Errorf("auths[%s] = %v; want %s", a, got, want)
		}
		if h, ok := cfg["credHelpers"].(map[string]any)[a]; !ok || h != "" {
			t.Errorf("credHelpers[%s] = %v, %v; want the file's own credentials", a, h, ok)
		}
	}
	if auths["ghcr.io"] == nil || cfg["cliPluginsExtraDirs"] == nil || cfg["credsStore"] != "osxkeychain" {
		t.Errorf("the operator's own settings went: %v", cfg)
	}
	if len(base["auths"].(map[string]any)) != 1 {
		t.Error("the operator's config was changed in place")
	}
	if _, ok := withRegistryAuths(map[string]any{}, "u", "p", addrs)["credHelpers"]; ok {
		t.Error("credHelpers added without a credentials store")
	}
}

// TestSetupRegistryAuth checks the platform's docker config: private, with the account
// for each registry address (the relay's too), the operator's config and entries kept,
// and DOCKER_CONFIG pointing at it. Without a password nothing changes.
func TestSetupRegistryAuth(t *testing.T) {
	src, data := t.TempDir(), t.TempDir()
	const operator = `{"currentContext":"colima-tarmac","auths":{}}`
	os.WriteFile(filepath.Join(src, "config.json"), []byte(operator), 0o644)
	os.MkdirAll(filepath.Join(src, "buildx"), 0o755)
	t.Setenv("DOCKER_CONFIG", src)
	t.Setenv("REGISTRY_URL", "localhost:5050")
	t.Setenv("REGISTRY_USER", "")
	old := fleet.cfg.Relay.Registry
	fleet.cfg.Relay.Registry = "192.168.64.1:15050"
	t.Cleanup(func() { fleet.cfg.Relay.Registry = old })

	t.Setenv("REGISTRY_PASSWORD", "")
	if err := setupRegistryAuth(data); err != nil || os.Getenv("DOCKER_CONFIG") != src {
		t.Fatalf("without a password: %v, DOCKER_CONFIG=%s", err, os.Getenv("DOCKER_CONFIG"))
	}

	t.Setenv("REGISTRY_PASSWORD", "s3cret")
	if err := setupRegistryAuth(data); err != nil {
		t.Fatal(err)
	}
	dir := os.Getenv("DOCKER_CONFIG")
	if want, _ := filepath.Abs(filepath.Join(data, "docker")); dir != want {
		t.Fatalf("DOCKER_CONFIG = %s; want %s", dir, want)
	}
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("config dir: %v; want mode 0700", err)
	}
	path := filepath.Join(dir, "config.json")
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("config.json: %v; want mode 0600", err)
	}
	var cfg struct {
		CurrentContext string
		Auths          map[string]struct{ Auth string }
	}
	b, _ := os.ReadFile(path)
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	want := base64.StdEncoding.EncodeToString([]byte("tarmac:s3cret"))
	for _, a := range []string{"127.0.0.1:5050", "localhost:5050", "127.0.0.1:15051", "192.168.64.1:15050"} {
		if cfg.Auths[a].Auth != want {
			t.Errorf("no account for %s: %+v", a, cfg.Auths)
		}
	}
	if cfg.CurrentContext != "colima-tarmac" {
		t.Errorf("the operator's settings went: %s", b)
	}
	if target, err := os.Readlink(filepath.Join(dir, "buildx")); err != nil || target != filepath.Join(src, "buildx") {
		t.Errorf("buildx isn't linked to the operator's: %q, %v", target, err)
	}
	if b, _ := os.ReadFile(filepath.Join(src, "config.json")); string(b) != operator {
		t.Errorf("the operator's config.json changed: %s", b)
	}
	// Again, from the same operator config (a restart): existing links are no trouble.
	t.Setenv("DOCKER_CONFIG", src)
	if err := setupRegistryAuth(data); err != nil {
		t.Fatalf("second start: %v", err)
	}
}

// TestAuthorizeRegistry checks the registry's API calls carry its account, if it has one.
func TestAuthorizeRegistry(t *testing.T) {
	t.Setenv("REGISTRY_USER", "")
	t.Setenv("REGISTRY_PASSWORD", "s3cret")
	req, _ := http.NewRequest(http.MethodGet, "http://localhost:5050/v2/_catalog", nil)
	authorizeRegistry(req)
	if u, p, ok := req.BasicAuth(); !ok || u != "tarmac" || p != "s3cret" {
		t.Errorf("BasicAuth() = %q, %q, %v", u, p, ok)
	}
	t.Setenv("REGISTRY_PASSWORD", "")
	req, _ = http.NewRequest(http.MethodGet, "http://localhost:5050/v2/_catalog", nil)
	authorizeRegistry(req)
	if _, _, ok := req.BasicAuth(); ok {
		t.Error("credentials sent without a password")
	}
}
