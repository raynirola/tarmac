// Reaching the dashboard from other devices on the local network. The API listens on
// loopback; the edge router forwards requests for the names in DASHBOARD_HOSTS (e.g.
// tarmac.local, announced over Bonjour by `just dev`) to it, with the Host they were
// sent to and the client's address in X-Forwarded-For.

package main

import (
	"net"
	"net/http"
	"os"
	"strings"
)

// dashboardHosts are the names besides localhost the API answers as, from DASHBOARD_HOSTS.
var dashboardHosts = parseHosts(os.Getenv("DASHBOARD_HOSTS"))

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

// requestHost is the host a request was sent to, lowercased, without its port,
// brackets or a trailing dot.
func requestHost(r *http.Request) string {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
}

// clientIP is the address a request came from. For one the edge router forwarded from
// the local network (from loopback, to a DASHBOARD_HOSTS name), that's the address it
// put last in X-Forwarded-For; otherwise the connection's own.
func clientIP(r *http.Request) string {
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	if parsed := net.ParseIP(ip); parsed == nil || !parsed.IsLoopback() || !dashboardHosts[requestHost(r)] {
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
