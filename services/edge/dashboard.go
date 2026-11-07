// The dashboard on the local network: requests for a host in DASHBOARD_HOSTS (e.g.
// tarmac.local, which `just dev` announces over Bonjour) go to the API, so a phone or
// another computer can open the dashboard at http://tarmac.local while the API itself
// keeps listening on loopback only.

package main

import (
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

// dashboardHosts parses a comma-separated host list, lowercased, without ports or a
// trailing dot.
func dashboardHosts(list string) map[string]bool {
	hosts := map[string]bool{}
	for _, h := range strings.Split(list, ",") {
		if h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), ".")); h != "" {
			hosts[h] = true
		}
	}
	return hosts
}

// withDashboard sends requests for one of hosts to the API at upstream (host:port),
// keeping their Host so the API knows which name it was opened as, and everything else
// to apps.
func withDashboard(hosts map[string]bool, upstream string, apps http.Handler) http.Handler {
	if len(hosts) == 0 {
		return apps
	}
	u := &url.URL{Scheme: "http", Host: upstream}
	dashboard := &httputil.ReverseProxy{
		FlushInterval: -1, // stream logs and events as they come
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(u)
			r.Out.Host = r.In.Host
			r.SetXForwarded()
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Warn("dashboard upstream error", "host", r.Host, "err", err)
			http.Error(w, "The dashboard isn't responding right now. Try again in a moment.", http.StatusBadGateway)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hosts[hostOnly(r.Host)] {
			dashboard.ServeHTTP(w, r)
			return
		}
		apps.ServeHTTP(w, r)
	})
}

// hostOnly is a Host header lowercased, without its port or a trailing dot.
func hostOnly(host string) string {
	host = strings.ToLower(host)
	if i := strings.LastIndexByte(host, ':'); i >= 0 && !strings.Contains(host[i:], "]") {
		host = host[:i]
	}
	return strings.TrimSuffix(strings.Trim(host, "[]"), ".")
}
