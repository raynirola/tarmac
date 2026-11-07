// Tests for the registry's credentials (registry_auth.go): only the commands that move
// images through the registry get its account, from a private docker config holding it
// for registryHere alone; builds and every other tool get a config without any registry
// credentials, keeping the operator's other settings; the registry's API calls send them.

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestDockerConfigCredentials checks the tools' config keeps none of the operator's
// credentials but its other settings, and the registry's holds its account for
// registryHere and nothing else.
func TestDockerConfigCredentials(t *testing.T) {
	base := map[string]any{
		"auths":               map[string]any{"ghcr.io": map[string]any{"auth": "x"}, "localhost:5050": map[string]any{"auth": "y"}},
		"credsStore":          "osxkeychain",
		"credHelpers":         map[string]any{"gcr.io": "gcloud"},
		"cliPluginsExtraDirs": []any{"/opt/homebrew/lib/docker/cli-plugins"},
	}
	tools := withoutCredentials(base)
	for _, k := range credentialKeys {
		if _, ok := tools[k]; ok {
			t.Errorf("the tools' config keeps %s: %v", k, tools)
		}
	}
	if tools["cliPluginsExtraDirs"] == nil {
		t.Errorf("the operator's own settings went: %v", tools)
	}
	reg := registryAuthConfig(base, "tarmac", "s3cret")
	auths := reg["auths"].(map[string]any)
	want := base64.StdEncoding.EncodeToString([]byte("tarmac:s3cret"))
	if len(auths) != 1 || auths[registryHere].(map[string]any)["auth"] != want {
		t.Errorf("registry auths = %v; want only %s", auths, registryHere)
	}
	if reg["credsStore"] != nil || reg["credHelpers"] != nil || reg["cliPluginsExtraDirs"] == nil {
		t.Errorf("registry config = %v", reg)
	}
	if len(base["auths"].(map[string]any)) != 2 || base["credsStore"] != "osxkeychain" {
		t.Error("the operator's config was changed in place")
	}
}

// setRegistryConfigs restores the platform's docker configs after a test.
func setRegistryConfigs(t *testing.T) {
	tools, reg := toolDockerConfig, registryDockerConfig
	t.Cleanup(func() { toolDockerConfig, registryDockerConfig = tools, reg })
}

// TestSetupRegistryAuth checks the platform's docker configs: both private, the tools'
// without credentials and the registry's with its account for registryHere only, the
// operator's config and entries kept, and the process's DOCKER_CONFIG left alone.
func TestSetupRegistryAuth(t *testing.T) {
	setRegistryConfigs(t)
	src, data := t.TempDir(), t.TempDir()
	const operator = `{"currentContext":"colima-tarmac","auths":{"localhost:5050":{"auth":"b3A6cHc="}},"credsStore":"desktop"}`
	os.WriteFile(filepath.Join(src, "config.json"), []byte(operator), 0o644)
	os.MkdirAll(filepath.Join(src, "buildx"), 0o755)
	t.Setenv("DOCKER_CONFIG", src)
	t.Setenv("REGISTRY_USER", "")

	t.Setenv("REGISTRY_PASSWORD", "")
	if err := setupRegistryAuth(data); err != nil || registryDockerConfig != "" || os.Getenv("DOCKER_CONFIG") != src {
		t.Fatalf("without a password: %v, registry config %q, DOCKER_CONFIG=%s", err, registryDockerConfig, os.Getenv("DOCKER_CONFIG"))
	}

	t.Setenv("REGISTRY_PASSWORD", "s3cret")
	if err := setupRegistryAuth(data); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("DOCKER_CONFIG") != src {
		t.Errorf("DOCKER_CONFIG changed to %s", os.Getenv("DOCKER_CONFIG"))
	}
	wantTools, _ := filepath.Abs(filepath.Join(data, "docker"))
	wantReg, _ := filepath.Abs(filepath.Join(data, "docker-registry"))
	if toolDockerConfig != wantTools || registryDockerConfig != wantReg {
		t.Fatalf("configs = %s, %s; want %s, %s", toolDockerConfig, registryDockerConfig, wantTools, wantReg)
	}
	read := func(dir string) (cfg struct {
		CurrentContext string
		CredsStore     string
		Auths          map[string]struct{ Auth string }
	}) {
		t.Helper()
		if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v; want mode 0700", dir, err)
		}
		path := filepath.Join(dir, "config.json")
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v; want mode 0600", path, err)
		}
		b, _ := os.ReadFile(path)
		if err := json.Unmarshal(b, &cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.CurrentContext != "colima-tarmac" || cfg.CredsStore != "" {
			t.Errorf("%s: %s", path, b)
		}
		if target, err := os.Readlink(filepath.Join(dir, "buildx")); err != nil || target != filepath.Join(src, "buildx") {
			t.Errorf("buildx isn't linked to the operator's in %s: %q, %v", dir, target, err)
		}
		return cfg
	}
	if tools := read(toolDockerConfig); len(tools.Auths) != 0 {
		t.Errorf("the tools' config holds credentials: %+v", tools.Auths)
	}
	reg := read(registryDockerConfig)
	want := base64.StdEncoding.EncodeToString([]byte("tarmac:s3cret"))
	if len(reg.Auths) != 1 || reg.Auths[registryHere].Auth != want {
		t.Errorf("registry auths = %+v; want the account for %s only", reg.Auths, registryHere)
	}
	if b, _ := os.ReadFile(filepath.Join(src, "config.json")); string(b) != operator {
		t.Errorf("the operator's config.json changed: %s", b)
	}
	// Again (a restart): existing links are no trouble.
	if err := setupRegistryAuth(data); err != nil {
		t.Fatalf("second start: %v", err)
	}
}

// TestBuildsGetNoRegistryAuth checks no build tool's environment points at the config
// with the registry's account: not Railpack, not buildx (even in a context that has it),
// only push, pull and tag under withRegistryAuth.
func TestBuildsGetNoRegistryAuth(t *testing.T) {
	setRegistryConfigs(t)
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	t.Setenv("REGISTRY_PASSWORD", "s3cret")
	if err := setupRegistryAuth(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	config := func(env []string) string { return envMap(env)["DOCKER_CONFIG"] }
	if got := config(toolEnv("")); got != toolDockerConfig {
		t.Errorf("toolEnv DOCKER_CONFIG = %s; want %s", got, toolDockerConfig)
	}
	if got := config(toolEnv("", "DOCKER_CONFIG="+registryDockerConfig)); got != toolDockerConfig {
		t.Errorf("a passed DOCKER_CONFIG wins: %s", got)
	}
	secrets, err := buildSecrets([]string{"APP_KEY=k"})
	if err != nil {
		t.Fatal(err)
	}
	defer secrets.cleanup()
	if got := config(toolEnv("", secrets.env...)); got != toolDockerConfig {
		t.Errorf("railpack build DOCKER_CONFIG = %s", got)
	}
	reg := withRegistryAuth(context.Background())
	for _, args := range [][]string{{"buildx", "build", "--builder", "b", "."}, {"build", "."}, {"run", "img"}, {"exec", "c", "sh"},
		{"image", "inspect", "x"}, {"login", "localhost:5050"}, {}} {
		for _, ctx := range []context.Context{context.Background(), reg} {
			if got := config(registryEnv(ctx, args, toolEnv(""))); got != toolDockerConfig {
				t.Errorf("%q gets DOCKER_CONFIG %s", args, got)
			}
		}
	}
	for _, cmd := range []string{"push", "pull", "tag"} {
		env := registryEnv(reg, []string{cmd, "x"}, toolEnv(""))
		if got := config(env); got != registryDockerConfig {
			t.Errorf("%s gets DOCKER_CONFIG %s; want the registry's", cmd, got)
		}
		if n := slices.IndexFunc(env, func(kv string) bool { return kv == "DOCKER_CONFIG="+toolDockerConfig }); n >= 0 {
			t.Errorf("%s keeps the tools' DOCKER_CONFIG too: %q", cmd, env)
		}
		if got := config(registryEnv(context.Background(), []string{cmd, "x"}, toolEnv(""))); got != toolDockerConfig {
			t.Errorf("%s outside withRegistryAuth gets %s", cmd, got)
		}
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
