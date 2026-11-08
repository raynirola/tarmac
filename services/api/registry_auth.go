// Access to the platform's image registry, which compose.yaml runs with token auth:
// every push, pull and API call carries a short-lived token scoped to the repositories
// it needs (registry_token.go, registry_scope.go). No docker config holds any registry
// credential: the API mints a token for each push and pull and hands it to that
// node's Docker daemon in the request's X-Registry-Auth (runtime_transfer.go), so a
// node's daemon only ever sees a pull token for the one repository it's fetching,
// valid for minutes. REGISTRY_USER and REGISTRY_PASSWORD are the platform's own
// credential for the token endpoint (registry_token_server.go), which stays on the
// control plane.
//
// The platform's docker CLI runs with a docker config of its own, written at start-up
// under the data dir, without any registry credentials, not even the operator's own
// (DOCKER_CONFIG's logins, credential stores and helpers): during a build BuildKit asks
// the buildx client for credentials for each registry the build names, and inside a
// builder localhost is the builder's own, where a tenant's build can serve a registry
// of its own at the platform registry's address. A pull outside the builders' mirrors
// (an app deployed from a public image, the relays' image) is therefore anonymous,
// within Docker Hub's anonymous rate limit.
//
// Docker hands a registry token only to the registry it was given for, so a public
// registry that redirects a node's pull into the internal one gets nothing; no
// container reaches the registry or its relays (the node network policy, egress.go)
// either. Nodes pull by digest, so an image changed in the registry isn't run.

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
)

// registryCredentials are the platform's credential for the registry's token endpoint
// from the environment; password is "" when it has none (the endpoint then isn't
// served; insecure development setups only, see service_credentials.go).
func registryCredentials() (user, password string) {
	return env("REGISTRY_USER", "tarmac"), os.Getenv("REGISTRY_PASSWORD")
}

// toolDockerConfig is the platform's docker config dir, without any registry
// credentials, for every tool (toolenv.go; setupRegistryAuth). Empty, the operator's
// DOCKER_CONFIG is used as it is.
var toolDockerConfig string

// setupRegistryAuth loads (or makes) the registry's token signing key and certificate
// (registry_token.go), and writes the platform's docker config, dataDir/docker, private
// to this user and made from the operator's (DOCKER_CONFIG, else ~/.docker) without
// its credentials, whose other entries (buildx builders, contexts, plugins) are linked
// in so builders carry on as before. The process's own DOCKER_CONFIG stays as it is.
func setupRegistryAuth(dataDir string) error {
	signer, renewed, err := loadRegistrySigner(dataDir)
	if err != nil {
		return err
	}
	if renewed {
		slog.Warn("made a new registry token certificate; the registry reads it only as it starts: run `just up` (or restart the registry)",
			"cert", registryCertPath(dataDir))
	}
	registryTokens = signer
	src := os.Getenv("DOCKER_CONFIG")
	if src == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		src = filepath.Join(home, ".docker")
	}
	src, err = filepath.Abs(src)
	if err != nil {
		return err
	}
	base, err := readDockerConfig(filepath.Join(src, "config.json"))
	if err != nil {
		return err
	}
	tools, err := writeDockerConfig(src, filepath.Join(dataDir, "docker"), withoutCredentials(base))
	if err != nil {
		return err
	}
	toolDockerConfig = tools
	return nil
}

// writeDockerConfig writes cfg as the config.json of the docker config dir dst (made
// private to this user), links the operator's entries from src into it, and returns
// dst's absolute path.
func writeDockerConfig(src, dst string, cfg map[string]any) (string, error) {
	dst, err := filepath.Abs(dst)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(dst, 0o700); err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(cfg, "", "\t")
	if err != nil {
		return "", err
	}
	if err := writePrivateFile(filepath.Join(dst, "config.json"), b); err != nil {
		return "", err
	}
	if src != dst {
		if err := linkDockerConfigEntries(src, dst); err != nil {
			return "", err
		}
	}
	return dst, nil
}

// credentialKeys are the docker config fields that hold registry credentials or say
// where to find them.
var credentialKeys = []string{"auths", "credsStore", "credHelpers"}

// withoutCredentials is a docker config without any registry credentials: no accounts,
// and no credentials store or helpers to ask for them.
func withoutCredentials(cfg map[string]any) map[string]any {
	out := make(map[string]any, len(cfg))
	for k, v := range cfg {
		if !slices.Contains(credentialKeys, k) {
			out[k] = v
		}
	}
	return out
}

// readDockerConfig reads a docker config.json as JSON fields; a missing file is an
// empty config.
func readDockerConfig(path string) (map[string]any, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	cfg := map[string]any{}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	return cfg, nil
}

// writePrivateFile writes b to path readable by this user only, replacing the file in
// one step so no reader sees it half written.
func writePrivateFile(path string, b []byte) error { return writeFileAtomic(path, b, 0o600) }

// writeFileAtomic writes b to path with mode perm, replacing the file in one step so
// no reader sees it half written.
func writeFileAtomic(path string, b []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// linkDockerConfigEntries links each entry of the operator's docker config dir src
// (buildx, contexts, cli-plugins...), other than config.json, into dst, unless dst has
// it already.
func linkDockerConfigEntries(src, dst string) error {
	entries, err := os.ReadDir(src)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() == "config.json" {
			continue
		}
		link := filepath.Join(dst, e.Name())
		if _, err := os.Lstat(link); err == nil {
			continue
		}
		if err := os.Symlink(filepath.Join(src, e.Name()), link); err != nil {
			return err
		}
	}
	return nil
}
