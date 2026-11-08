// The registry's token endpoint, the realm compose.yaml names: a client the registry
// turns away (401, "Bearer realm=...") asks it for a token, with the platform's
// credential (REGISTRY_USER, REGISTRY_PASSWORD) as basic auth, and gets one with what
// it may have of the scopes it asked for (registryGrant). The platform's own pushes
// and pulls never come here (they're handed tokens minted in-process, registry_auth.go):
// it's for an operator's docker on the control plane, e.g. `docker login` and a pull
// to look at an image. It never grants a push.
//
// It listens on a listener of its own, on a loopback address only
// (REGISTRY_TOKEN_ADDR), never the API's: the edge router forwards dashboard requests
// to the API, and the endpoint must not be reachable through it or by users. The
// control plane's Docker reaches it through Lima's host gateway, which every node's
// network policy (egress.go) keeps containers from. Without a REGISTRY_PASSWORD it
// isn't served.

package main

import (
	"crypto/subtle"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// registryTokenAddr is where the token endpoint listens: REGISTRY_TOKEN_ADDR, a
// loopback address.
func registryTokenAddr() string { return env("REGISTRY_TOKEN_ADDR", "127.0.0.1:5049") }

// serveRegistryTokens serves the token endpoint until it fails, which it logs: the
// platform's own pushes and pulls don't need it. A non-loopback address isn't served.
func serveRegistryTokens() {
	addr := registryTokenAddr()
	if _, password := registryCredentials(); password == "" {
		slog.Warn("no REGISTRY_PASSWORD: the registry's token endpoint isn't served")
		return
	}
	if !loopbackName(urlHost("//" + addr)) {
		slog.Error("REGISTRY_TOKEN_ADDR must be a loopback address; the registry's token endpoint isn't served", "addr", addr)
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /token", handleRegistryToken)
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: time.Minute}
	slog.Info("registry token endpoint listening", "addr", addr)
	if err := srv.ListenAndServe(); err != nil {
		slog.Error("registry token endpoint", "err", err)
	}
}

// handleRegistryToken answers GET /token?service=...&scope=type:name:actions...: with
// the platform's credential, a token of the GC subject (list, read, delete; never
// push) for what it may have of the scopes asked for (none asked, none granted: enough
// for docker login).
func handleRegistryToken(w http.ResponseWriter, r *http.Request) {
	if !platformRegistryCredential(r) {
		w.Header().Set("WWW-Authenticate", `Basic realm="tarmac registry tokens"`)
		http.Error(w, "the platform's registry credential is required", http.StatusUnauthorized)
		return
	}
	if svc := r.URL.Query().Get("service"); svc != "" && svc != registryService {
		http.Error(w, "unknown service", http.StatusBadRequest)
		return
	}
	var want []registryAccess
	for _, s := range r.URL.Query()["scope"] {
		want = append(want, parseRegistryScopes(s)...)
	}
	token, err := registryTokens.sign(registryGC, registryGrant(registryGC, want))
	if err != nil {
		http.Error(w, "couldn't sign a token", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": token, "access_token": token,
		"expires_in": int(registryTokenTTL.Seconds()), "issued_at": time.Now().UTC().Format(time.RFC3339)})
}

// platformRegistryCredential reports whether r carries the platform's registry
// credential as basic auth, compared in constant time.
func platformRegistryCredential(r *http.Request) bool {
	user, password := registryCredentials()
	u, p, ok := r.BasicAuth()
	if !ok || password == "" || registryTokens == nil {
		return false
	}
	userOK := subtle.ConstantTimeCompare([]byte(u), []byte(user))
	passOK := subtle.ConstantTimeCompare([]byte(p), []byte(password))
	return userOK&passOK == 1
}

// parseRegistryScopes reads a scope parameter: space-separated type:name:actions
// entries, actions comma-separated. Entries that don't parse are left out.
func parseRegistryScopes(s string) []registryAccess {
	var out []registryAccess
	for _, f := range strings.Fields(s) {
		typ, rest, ok := strings.Cut(f, ":")
		i := strings.LastIndex(rest, ":")
		if !ok || i <= 0 || typ == "" {
			continue
		}
		out = append(out, registryAccess{Type: typ, Name: rest[:i], Actions: strings.Split(rest[i+1:], ",")})
	}
	return out
}
