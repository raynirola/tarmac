// The environment of the platform's own tools: the docker CLI, buildx and Railpack run
// on the control plane with a small, explicit environment instead of the API's own,
// which holds the platform's secrets (database URL, storage and KMS keys). Tenant
// values reach them only where a tool needs to read a value from its environment
// (docker -e KEY, railpack --env KEY), never under a name the tool itself reads for its
// own configuration (DOCKER_HOST, HTTPS_PROXY, PATH...), and always before the
// platform's entries, which win.

package main

import (
	"os"
	"strings"
)

// toolEnvKeys are what the platform's tools get from the API's environment: where to
// find programs and the user's docker config (the platform's own, without registry
// credentials, once set up: registry_auth.go), and the operator's choice of Docker
// daemon. Nothing else, so no platform secret reaches them.
var toolEnvKeys = []string{"PATH", "HOME", "TMPDIR", "USER", "LOGNAME",
	"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "DOCKER_CERT_PATH", "DOCKER_TLS_VERIFY"}

// dockerDaemonKeys choose the Docker daemon; a node's own DOCKER_HOST replaces them all.
var dockerDaemonKeys = map[string]bool{"DOCKER_HOST": true, "DOCKER_CONTEXT": true, "DOCKER_CERT_PATH": true, "DOCKER_TLS_VERIFY": true}

// toolEnv is the environment for one of the platform's tools: passed (KEY=value pairs
// the tool reads by name), less any under a name the tool reads for itself, then the
// platform's own entries from toolEnvKeys, with dockerHost, if set, as DOCKER_HOST.
// A duplicate key takes its last value, so the platform's entries win.
func toolEnv(dockerHost string, passed ...string) []string {
	env := make([]string, 0, len(passed)+len(toolEnvKeys)+1)
	for _, kv := range passed {
		if k, _, _ := strings.Cut(kv, "="); !toolReservedKey(k) {
			env = append(env, kv)
		}
	}
	for _, k := range toolEnvKeys {
		if dockerHost != "" && dockerDaemonKeys[k] {
			continue
		}
		if k == "DOCKER_CONFIG" && toolDockerConfig != "" { // no registry credentials (registry_auth.go)
			env = append(env, k+"="+toolDockerConfig)
		} else if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	if dockerHost != "" {
		env = append(env, "DOCKER_HOST="+dockerHost)
	}
	return env
}

// reservedToolNames are variable names that configure the platform's tools themselves
// (or the Go and C runtimes they're built on) rather than the app; reservedToolPrefixes
// and the _PROXY suffix cover whole families.
var (
	reservedToolNames = map[string]bool{"PATH": true, "HOME": true, "TMPDIR": true, "TMP": true, "TEMP": true,
		"USER": true, "LOGNAME": true, "SHELL": true, "PWD": true, "ENV": true, "BASH_ENV": true, "IFS": true,
		"GODEBUG": true, "GOGC": true, "GOMAXPROCS": true, "GOMEMLIMIT": true, "GOTRACEBACK": true, "GOCOVERDIR": true}
	reservedToolPrefixes = []string{"DOCKER_", "BUILDX_", "BUILDKIT_", "COMPOSE_", "NOTARY_", "LD_", "DYLD_",
		"MALLOC", "SSL_", "SSH_", "GIT_", "XDG_", "OTEL_", "MISE_", "RTX_"}
)

// toolReservedKey says a variable's name is one a platform tool reads for its own
// configuration, so a tenant's value must never sit under it in a tool's environment.
// Names are compared ignoring case (http_proxy is read as well as HTTP_PROXY).
func toolReservedKey(k string) bool {
	k = strings.ToUpper(k)
	if reservedToolNames[k] || strings.HasSuffix(k, "_PROXY") {
		return true
	}
	for _, p := range reservedToolPrefixes {
		if strings.HasPrefix(k, p) {
			return true
		}
	}
	return false
}

// passEnv is how docker run or exec passes KEY=value to a container: as -e KEY, with
// the value in the docker client's environment (returned as env), so it stays out of
// process listings; or, for a name the client reads for itself, as -e KEY=value in the
// arguments, since in the client's environment it would reconfigure the client.
func passEnv(k, v string) (flags []string, env string) {
	if toolReservedKey(k) {
		return []string{"-e", k + "=" + v}, ""
	}
	return []string{"-e", k}, k + "=" + v
}
