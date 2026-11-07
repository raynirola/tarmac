// Where the dashboard is reached. On this machine it has a host of its own, DASHBOARD_URL
// (tarmac.localhost by default), rather than localhost: cookies ignore ports, so one set
// on localhost would also go to every app published on a localhost port. Browser
// requests to the API's loopback address are sent there instead. Apps' ports on a
// loopback address still get cookies sent to the dashboard's host, so a session only
// counts on the scheme and host it was made on (sessionScope).
//
// From other devices on the local network, the edge router forwards requests for the
// names in DASHBOARD_HOSTS (e.g. tarmac.local, announced over Bonjour by `just dev`) to
// the API over HTTPS, with the Host they were sent to, the client's address in
// X-Forwarded-For, the scheme in X-Forwarded-Proto, and EDGE_SECRET in X-Tarmac-Edge.
// Those forwarded headers are trusted only with that secret.

package main

import (
	"crypto/subtle"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
)

// defaultDashboardURL is where the dashboard is opened when DASHBOARD_URL is unset.
const defaultDashboardURL = "http://tarmac.localhost:8080"

// edgeHeader carries EDGE_SECRET on the requests the edge router forwards.
const edgeHeader = "X-Tarmac-Edge"

var (
	// dashboardHosts are the names besides localhost the API answers as, from DASHBOARD_HOSTS.
	dashboardHosts = parseHosts(os.Getenv("DASHBOARD_HOSTS"))
	// dashboardHost is DASHBOARD_URL's host, which the API also answers as.
	dashboardHost = urlHost(env("DASHBOARD_URL", defaultDashboardURL))
	// edgeSecret is the secret the edge router proves itself with (EDGE_SECRET); empty,
	// no request's forwarded headers are trusted.
	edgeSecret = os.Getenv("EDGE_SECRET")
)

// parseHosts parses a comma-separated host list, lowercased, without a trailing dot.
func parseHosts(list string) map[string]bool {
	hosts := map[string]bool{}
	for _, h := range strings.Split(list, ",") {
		if h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), ".")); h != "" {
			hosts[h] = true
		}
	}
	return hosts
}

// urlHost is a URL's host, lowercased, without its port or a trailing dot; "" if it
// doesn't parse.
func urlHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
}

// requestHost is the host a request was sent to, lowercased, without its port,
// brackets or a trailing dot.
func requestHost(r *http.Request) string {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
}

// loopbackName reports whether host is one of the loopback names the API listens as.
func loopbackName(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// servedHost reports whether the API answers requests addressed to host: a loopback
// name, the dashboard's host, or one in DASHBOARD_HOSTS.
func servedHost(host string) bool {
	return loopbackName(host) || host == dashboardHost || dashboardHosts[host]
}

// fromEdge reports whether the edge router forwarded r: it carries EDGE_SECRET.
func fromEdge(r *http.Request) bool {
	got := r.Header.Get(edgeHeader)
	return edgeSecret != "" && got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(edgeSecret)) == 1
}

// clientIP is the address a request came from. For one the edge router forwarded,
// that's the address it put last in X-Forwarded-For; for one from a proxy in
// TRUSTED_PROXIES, the client that proxy named (proxiedClient); otherwise the
// connection's own.
func clientIP(r *http.Request) string {
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	if !fromEdge(r) {
		if client, ok := proxiedClient(trustedProxies, ip, r.Header.Values("X-Forwarded-For")); ok {
			return client
		}
		return ip
	}
	xff := r.Header.Get("X-Forwarded-For")
	if xff == "" {
		return ip
	}
	last := strings.TrimSpace(xff[strings.LastIndexByte(xff, ',')+1:])
	if net.ParseIP(last) == nil {
		return ip
	}
	return last
}

// secureRequest reports whether r came over HTTPS: directly, or to the edge router,
// which forwarded it.
func secureRequest(r *http.Request) bool {
	return r.TLS != nil || fromEdge(r) && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// sessionScope is what a dashboard session made or used on r is bound to: the scheme
// and host r was sent to, so a session cookie only works where it was set. A cookie
// that reached an app (cookies ignore ports, so one on a localhost name goes to apps on
// localhost ports) then can't be used over the edge or from another host, and a
// session made elsewhere can't be planted on the dashboard's host. ok is false on a
// loopback name while the dashboard has a host of its own: no session is made or
// accepted there, on any path.
func sessionScope(r *http.Request) (scope string, ok bool) {
	host := requestHost(r)
	if loopbackName(host) && !loopbackName(dashboardHost) {
		return "", false
	}
	if secureRequest(r) {
		return "https://" + host, true
	}
	return "http://" + host, true
}

// boundSession is the value a session's stored hash is made from: its token bound to
// a sessionScope.
func boundSession(scope, token string) string { return scope + " " + token }

// atDashboardURL reports whether r was sent to the dashboard's own URL (its scheme and
// host), where GitHub returns after authorizing.
func atDashboardURL(dashboardURL string, r *http.Request) bool {
	u, err := url.Parse(dashboardURL)
	return err == nil && requestHost(r) == urlHost(dashboardURL) && (u.Scheme == "https") == secureRequest(r)
}

// loopbackRedirect is where a browser request to the API's loopback address goes
// instead, with the redirect's status: the same page on the dashboard's own host
// (307), or, for a form sent from a page still open there, the page it was sent from
// (303: a browser resends a redirected form without its origin, which is refused). ok
// is false for requests that stay: API calls, webhooks, health checks, and all of them
// when the dashboard itself is on a loopback name.
func loopbackRedirect(dashboardURL string, r *http.Request) (to string, status int, ok bool) {
	if dash := urlHost(dashboardURL); dash == "" || loopbackName(dash) || !loopbackName(requestHost(r)) {
		return "", 0, false
	}
	p := r.URL.Path
	if r.Header.Get("Authorization") != "" || p == "/healthz" || strings.HasPrefix(p, "/v1/") || strings.HasPrefix(p, "/webhooks/") {
		return "", 0, false
	}
	base := strings.TrimSuffix(dashboardURL, "/")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return base + refererPath(r), http.StatusSeeOther, true
	}
	return base + r.URL.RequestURI(), http.StatusTemporaryRedirect, true
}

// onDashboardHost sends browser requests made to the API's loopback address to the
// dashboard's own host, removing the dashboard's cookies that came with one: apps on
// localhost ports may have seen them. A session cookie there signs nobody in
// (sessionScope), so there's no session to end.
func (s *server) onDashboardHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		to, status, ok := loopbackRedirect(s.dashboardURL, r)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		if token := requestSession(r); token != "" {
			var userID string
			if s.db.QueryRow(r.Context(), `DELETE FROM sessions WHERE token_hash = $1 RETURNING user_id`, hashSecret(token)).Scan(&userID) == nil {
				s.revoked(userID) // what the session holds open closes too
			}
		}
		for _, name := range []string{sessionCookie, workspaceCookie} {
			if _, ok := requestCookie(r, name, "/"); ok {
				clearCookie(w, r, name, "/")
			}
		}
		http.Redirect(w, r, to, status)
	})
}
