// Tests for the platform's docker config and registry set-up (registry_auth.go): builds
// and every other tool get a config without any registry credentials, keeping the
// operator's other settings; no docker command gets one with credentials; the token
// signer is set up.

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestDockerConfigCredentials checks the tools' config keeps none of the operator's
// credentials but its other settings.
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
	if len(base["auths"].(map[string]any)) != 2 || base["credsStore"] != "osxkeychain" {
		t.Error("the operator's config was changed in place")
	}
}

// setRegistryConfigs restores the platform's docker config and token signer after a test.
func setRegistryConfigs(t *testing.T) {
	tools, signer := toolDockerConfig, registryTokens
	t.Cleanup(func() { toolDockerConfig, registryTokens = tools, signer })
}

// TestSetupRegistryAuth checks the platform's docker config: private, without
// credentials, the operator's config and entries kept, the process's DOCKER_CONFIG left
// alone; and the token signer set up, keeping its key across restarts.
func TestSetupRegistryAuth(t *testing.T) {
	setRegistryConfigs(t)
	src, data := t.TempDir(), t.TempDir()
	const operator = `{"currentContext":"colima-tarmac","auths":{"localhost:5050":{"auth":"b3A6cHc="}},"credsStore":"desktop"}`
	os.WriteFile(filepath.Join(src, "config.json"), []byte(operator), 0o644)
	os.MkdirAll(filepath.Join(src, "buildx"), 0o755)
	t.Setenv("DOCKER_CONFIG", src)
	t.Setenv("REGISTRY_PASSWORD", "s3cret")

	if err := setupRegistryAuth(data); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("DOCKER_CONFIG") != src {
		t.Errorf("DOCKER_CONFIG changed to %s", os.Getenv("DOCKER_CONFIG"))
	}
	if registryTokens == nil {
		t.Fatal("no token signer")
	}
	wantTools, _ := filepath.Abs(filepath.Join(data, "docker"))
	if toolDockerConfig != wantTools {
		t.Fatalf("tools' config = %s; want %s", toolDockerConfig, wantTools)
	}
	if st, err := os.Stat(toolDockerConfig); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf("%s: %v; want mode 0700", toolDockerConfig, err)
	}
	path := filepath.Join(toolDockerConfig, "config.json")
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("%s: %v; want mode 0600", path, err)
	}
	var cfg struct {
		CurrentContext string
		CredsStore     string
		Auths          map[string]any
	}
	b, _ := os.ReadFile(path)
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.CurrentContext != "colima-tarmac" || cfg.CredsStore != "" || len(cfg.Auths) != 0 {
		t.Errorf("%s: %s", path, b)
	}
	if target, err := os.Readlink(filepath.Join(toolDockerConfig, "buildx")); err != nil || target != filepath.Join(src, "buildx") {
		t.Errorf("buildx isn't linked to the operator's: %q, %v", target, err)
	}
	if b, _ := os.ReadFile(filepath.Join(src, "config.json")); string(b) != operator {
		t.Errorf("the operator's config.json changed: %s", b)
	}
	// Again (a restart): existing links are no trouble, and the key stays the same.
	key := registryTokens.key
	if err := setupRegistryAuth(data); err != nil {
		t.Fatalf("second start: %v", err)
	}
	if !registryTokens.key.Equal(key) {
		t.Error("a restart made a new signing key")
	}
}

// TestNoDockerCommandGetsRegistryCredentials checks no tool's environment points at a
// docker config with credentials: not Railpack, not buildx, not a passed DOCKER_CONFIG.
func TestNoDockerCommandGetsRegistryCredentials(t *testing.T) {
	setRegistryConfigs(t)
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	if err := setupRegistryAuth(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	config := func(env []string) string { return envMap(env)["DOCKER_CONFIG"] }
	if got := config(toolEnv("")); got != toolDockerConfig {
		t.Errorf("toolEnv DOCKER_CONFIG = %s; want %s", got, toolDockerConfig)
	}
	if got := config(toolEnv("", "DOCKER_CONFIG=/elsewhere")); got != toolDockerConfig {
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
	for _, args := range [][]string{{"push", "x"}, {"pull", "x"}, {"tag", "a", "b"}, {"buildx", "build", "."}} {
		if got := config(dockerCmd(withNode(t.Context(), fleet.node(localNode)), args...).Env); got != toolDockerConfig {
			t.Errorf("%q gets DOCKER_CONFIG %s", args, got)
		}
	}
}
