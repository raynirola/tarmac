// Credentials for the platform's image registry, which compose.yaml runs with htpasswd
// accounts (REGISTRY_USER, REGISTRY_PASSWORD): every push and pull needs them. The
// platform's docker CLI gets them from a docker config of its own, written at start-up
// under the data dir, that holds them for registryHere only, the address every push and
// pull uses (here, and on each node through its relay). Its HTTP API calls
// (registry_gc.go) send them too.
//
// Only the commands that move images through the registry get that config. Every other
// docker command, builds above all, gets one without any registry credentials, not even
// the operator's own (DOCKER_CONFIG's logins, credential stores and helpers): during a
// build BuildKit asks the buildx client for credentials for each registry the build
// names, and inside a builder localhost is the builder's own, where a tenant's build can
// serve a registry of its own at the platform registry's address. A pull outside the
// builders' mirrors (an app deployed from a public image, the relays' image) is
// therefore anonymous, within Docker Hub's anonymous rate limit.
//
// Docker hands a registry's credentials only to that registry's own host, so a public
// registry that redirects a node's pull into the internal one gets nothing and is
// refused, and an app that reaches a relay can't read, push or delete images.
//
// One account serves every workspace, on purpose. registry:3's htpasswd auth lets any
// account reach every repository, so accounts per workspace would limit nothing; scoping
// needs the registry's token auth (a service issuing signed, repository-scoped tokens),
// a new component on every deploy's path. What it would protect against is narrow: no
// container (app, job or build step) reaches the registry or its relays (the node
// network policy) or holds the account, so only the control plane and a node's dockerd,
// during a pull, see it. Someone with root on a node can take it from a pull, but root on
// a node already reaches every container and volume there. Nodes pull by digest, so an
// image changed in the registry isn't run. Token auth, with pull-only tokens for nodes,
// is the follow-up once nodes run outside the operator's control.

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

// The platform's docker config dirs (setupRegistryAuth): toolDockerConfig, without any
// registry credentials, for every tool (toolenv.go); registryDockerConfig, with the
// registry's account, for registryCommands under withRegistryAuth only. Empty, the
// operator's DOCKER_CONFIG is used as it is.
var (
	toolDockerConfig     string
	registryDockerConfig string
)

// registryCommands are the docker commands that get the registry's account, and only
// in a context made by withRegistryAuth: never a build, run or exec.
var registryCommands = map[string]bool{"push": true, "pull": true, "tag": true}

type registryAuthKey struct{}

// withRegistryAuth is ctx with the registry's account given to its push, pull and tag
// commands (transferViaRegistry).
func withRegistryAuth(ctx context.Context) context.Context {
	return context.WithValue(ctx, registryAuthKey{}, true)
}

// registryEnv is a docker command's environment env, pointed at the docker config with
// the registry's account when the command is one of registryCommands run under
// withRegistryAuth; otherwise env as it is.
func registryEnv(ctx context.Context, args, env []string) []string {
	if on, _ := ctx.Value(registryAuthKey{}).(bool); !on || registryDockerConfig == "" ||
		len(args) == 0 || !registryCommands[args[0]] {
		return env
	}
	out := slices.DeleteFunc(slices.Clone(env), func(kv string) bool { return strings.HasPrefix(kv, "DOCKER_CONFIG=") })
	return append(out, "DOCKER_CONFIG="+registryDockerConfig)
}

// setupRegistryAuth writes the platform's docker configs, private to this user and made
// from the operator's (DOCKER_CONFIG, else ~/.docker), whose other entries (buildx
// builders, contexts, plugins) are linked in so builders carry on as before:
// dataDir/docker, without any registry credentials, becomes toolDockerConfig; and, when
// the registry has a password, dataDir/docker-registry, with only its account, becomes
// registryDockerConfig. The process's own DOCKER_CONFIG stays as it is.
func setupRegistryAuth(dataDir string) error {
	src := os.Getenv("DOCKER_CONFIG")
	if src == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		src = filepath.Join(home, ".docker")
	}
	src, err := filepath.Abs(src)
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
	toolDockerConfig, registryDockerConfig = tools, ""
	user, password := registryCredentials()
	if password == "" {
		return nil
	}
	reg, err := writeDockerConfig(src, filepath.Join(dataDir, "docker-registry"), registryAuthConfig(base, user, password))
	if err != nil {
		return err
	}
	registryDockerConfig = reg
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

// registryAuthConfig is a docker config with user and password as the account for
// registryHere, and no other credentials.
func registryAuthConfig(cfg map[string]any, user, password string) map[string]any {
	out := withoutCredentials(cfg)
	token := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
	out["auths"] = map[string]any{registryHere: map[string]any{"auth": token}}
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
