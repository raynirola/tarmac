// Credentials for the platform's image registry, which compose.yaml runs with htpasswd
// accounts (REGISTRY_USER, REGISTRY_PASSWORD): every push and pull needs them. The
// platform's docker CLI gets them from a docker config of its own, written at start-up
// under the data dir, that holds them for every address the registry is reached at:
// here, through each node's relay, and through the tunnel's forward and relay. Its HTTP
// API calls (registry_gc.go) send them too.
//
// Docker hands a registry's credentials only to that registry's own host, so a public
// registry that redirects a node's pull into the internal one gets nothing and is
// refused, and an app that reaches a relay can't read, push or delete images.

package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
)

// registryCredentials are the registry's account from the environment; password is ""
// when it has none (insecure development setups only, see service_credentials.go).
func registryCredentials() (user, password string) {
	return env("REGISTRY_USER", "tarmac"), os.Getenv("REGISTRY_PASSWORD")
}

// authorizeRegistry adds the registry's credentials, if it has any, to a request to its
// HTTP API.
func authorizeRegistry(req *http.Request) {
	if user, password := registryCredentials(); password != "" {
		req.SetBasicAuth(user, password)
	}
}

// registryAddresses are every address the platform's docker CLI reaches the registry at:
// here (and on each node, through its relay), as REGISTRY_URL names it, the tunnel's
// forward on the SSH host, and the relay on the nodes' network.
func registryAddresses() []string {
	var addrs []string
	for _, a := range []string{registryHere, env("REGISTRY_URL", "localhost:5050"), tunnelRegistryForward, fleet.cfg.Relay.Registry} {
		if a != "" && !slices.Contains(addrs, a) {
			addrs = append(addrs, a)
		}
	}
	return addrs
}

// setupRegistryAuth gives the platform's docker CLI the registry's credentials: it writes
// a docker config of its own to dataDir/docker (private to this user), made from the
// operator's (DOCKER_CONFIG, else ~/.docker) plus an account for each registry address,
// and points DOCKER_CONFIG at it, which every docker command then gets (toolenv.go).
// The operator's other entries (buildx builders, contexts, plugins) are linked in, so
// builders carry on as before. Without a registry password it changes nothing.
func setupRegistryAuth(dataDir string) error {
	user, password := registryCredentials()
	if password == "" {
		return nil
	}
	src := os.Getenv("DOCKER_CONFIG")
	if src == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		src = filepath.Join(home, ".docker")
	}
	dst, err := filepath.Abs(filepath.Join(dataDir, "docker"))
	if err != nil {
		return err
	}
	if src, err = filepath.Abs(src); err != nil {
		return err
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dst, 0o700); err != nil {
		return err
	}
	base, err := readDockerConfig(filepath.Join(src, "config.json"))
	if err != nil {
		return err
	}
	cfg, err := json.MarshalIndent(withRegistryAuths(base, user, password, registryAddresses()), "", "\t")
	if err != nil {
		return err
	}
	if err := writePrivateFile(filepath.Join(dst, "config.json"), cfg); err != nil {
		return err
	}
	if src != dst {
		if err := linkDockerConfigEntries(src, dst); err != nil {
			return err
		}
	}
	return os.Setenv("DOCKER_CONFIG", dst)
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

// withRegistryAuths is a docker config with user and password as the account for each
// of addrs, kept in the file itself: when the config sends credentials to a store
// (credsStore), each address is pointed back at the file (an empty credHelpers entry),
// since the store doesn't hold them.
func withRegistryAuths(cfg map[string]any, user, password string, addrs []string) map[string]any {
	out := make(map[string]any, len(cfg)+2)
	for k, v := range cfg {
		out[k] = v
	}
	auths := map[string]any{}
	if old, ok := cfg["auths"].(map[string]any); ok {
		for k, v := range old {
			auths[k] = v
		}
	}
	token := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
	for _, a := range addrs {
		auths[a] = map[string]any{"auth": token}
	}
	out["auths"] = auths
	if store, _ := cfg["credsStore"].(string); store != "" {
		helpers := map[string]any{}
		if old, ok := cfg["credHelpers"].(map[string]any); ok {
			for k, v := range old {
				helpers[k] = v
			}
		}
		for _, a := range addrs {
			helpers[a] = ""
		}
		out["credHelpers"] = helpers
	}
	return out
}

// writePrivateFile writes b to path readable by this user only, replacing the file in
// one step so no reader sees it half written.
func writePrivateFile(path string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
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
