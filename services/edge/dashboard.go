// The dashboard through the edge: requests for a host in DASHBOARD_HOSTS (e.g.
// tarmac.local, which `just dev` announces over Bonjour), or for DASHBOARD_URL's host
// when that URL is https, go to the API, so a phone or another computer can open the
// dashboard at https://tarmac.local while the API itself keeps listening on loopback
// only. They're served over HTTPS only, with the local CA's certificates (plain HTTP is
// redirected, and network names get HSTS so a browser never asks over HTTP again), so
// the dashboard's cookies stay Secure. A .localhost name only means this machine, so
// it's served to this machine only. When DASHBOARD_URL is plain HTTP (the API serving
// it itself), requests for its host are sent there: a session made here would be
// bound to this scheme, and GitHub returns to DASHBOARD_URL. Apps never get these
// hosts: the dashboard's cookies go to them.
//
// Each forwarded request carries EDGE_SECRET in X-Tarmac-Edge, which is what makes the
// API trust the client address and scheme the edge reports. The connection to the API
// is plain HTTP, so the secret is only sent to a loopback address.

package main

import (
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"
)

// edgeHeader carries the edge's secret (EDGE_SECRET) to the API.
const edgeHeader = "X-Tarmac-Edge"

// dashboard is how the edge serves the dashboard.
type dashboard struct {
	hosts     map[string]bool // served here, over HTTPS
	home      string          // DASHBOARD_URL when the API serves it itself; "" when it's https
	homeHost  string          // its host, whose requests are sent there
	upstream  string          // the API, host:port
	secret    string          // EDGE_SECRET; empty, the dashboard isn't served
	httpsPort string          // the HTTPS listener's port, for redirects
	httpPort  string          // the HTTP listener's port, never redirected back to
	hsts      time.Duration   // Strict-Transport-Security max-age for network names; 0, none
}

// newDashboard is the dashboard from the environment: DASHBOARD_HOSTS, DASHBOARD_URL,
// EDGE_SECRET, DASHBOARD_UPSTREAM (else API_ADDR) and DASHBOARD_HSTS_MAX_AGE, with the
// edge listening on httpAddr and tlsAddr.
func newDashboard(getenv func(string) string, httpAddr, tlsAddr string) dashboard {
	or := func(key, fallback string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return fallback
	}
	d := dashboard{hosts: dashboardHosts(getenv("DASHBOARD_HOSTS")), secret: getenv("EDGE_SECRET"),
		upstream: or("DASHBOARD_UPSTREAM", or("API_ADDR", "127.0.0.1:8080")), httpsPort: portOf(tlsAddr), httpPort: portOf(httpAddr),
		hsts: envDuration(getenv, "DASHBOARD_HSTS_MAX_AGE", 365*24*time.Hour)}
	d.addURL(or("DASHBOARD_URL", "http://tarmac.localhost:8080"))
	if d.secret != "" && !loopbackAddr(d.upstream) {
		slog.Error("DASHBOARD_UPSTREAM isn't a loopback address, so EDGE_SECRET would cross the network in clear: not serving the dashboard",
			"upstream", d.upstream)
		d.secret = ""
	}
	return d
}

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

// addURL takes the dashboard's URL: its host is served here when it's https, or sent
// to it when it's plain HTTP. localhost and IP addresses are left alone: the edge never
// serves the dashboard on them.
func (d *dashboard) addURL(dashboardURL string) {
	u, err := url.Parse(dashboardURL)
	if err != nil {
		return
	}
	h := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if !strings.Contains(h, ".") || net.ParseIP(h) != nil {
		return
	}
	if strings.EqualFold(u.Scheme, "https") {
		d.hosts[h] = true
		return
	}
	d.home, d.homeHost = strings.TrimSuffix(dashboardURL, "/"), h
}

// owns reports whether host is one of the dashboard's, which apps never get.
func (d dashboard) owns(host string) bool { return d.hosts[host] || host != "" && host == d.homeHost }

// portOf is the port of a listen address like ":443", "" for an address without one.
func portOf(addr string) string {
	_, port, _ := net.SplitHostPort(addr)
	return port
}

// loopbackAddr reports whether a host:port dials this machine's loopback.
func loopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return host == "" || strings.EqualFold(host, "localhost") || ip != nil && ip.IsLoopback()
}

// localName reports whether host is a localhost name, which only ever means this machine.
func localName(host string) bool { return host == "localhost" || strings.HasSuffix(host, ".localhost") }

// fromLoopback reports whether r came from this machine.
func fromLoopback(r *http.Request) bool {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// withDashboard sends requests for one of d's hosts to the API, over HTTPS only, keeping
// their Host so the API knows which name it was opened as, and those for the host of a
// plain-HTTP DASHBOARD_URL there; everything else goes to apps.
func withDashboard(d dashboard, apps http.Handler) http.Handler {
	if len(d.hosts) == 0 && d.homeHost == "" {
		return apps
	}
	u := &url.URL{Scheme: "http", Host: d.upstream}
	proxy := &httputil.ReverseProxy{
		FlushInterval: -1, // stream logs and events as they come
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(u)
			r.Out.Host = r.In.Host
			setForwarded(r)
			r.Out.Header.Set(edgeHeader, d.secret)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			slog.Warn("dashboard upstream error", "host", r.Host, "err", err)
			http.Error(w, "The dashboard isn't responding right now. Try again in a moment.", http.StatusBadGateway)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := hostOnly(r.Host)
		switch {
		case host != "" && host == d.homeHost:
			d.sendHome(w, r)
		case !d.hosts[host]:
			apps.ServeHTTP(w, r)
		case localName(host) && !fromLoopback(r), d.secret == "":
			http.Error(w, "The dashboard isn't available at this address.", http.StatusServiceUnavailable)
		case r.TLS == nil:
			http.Redirect(w, r, httpsURL(host, d.httpsPort, r.URL.RequestURI()), http.StatusTemporaryRedirect)
		default:
			if d.hstsFor(host) {
				w.Header().Set("Strict-Transport-Security", fmt.Sprintf("max-age=%d", int64(d.hsts.Seconds())))
			}
			proxy.ServeHTTP(w, r)
		}
	})
}

// hstsFor reports whether the dashboard's answers on host say to use HTTPS only from
// now on: for network names, when HTTPS is on its usual port (HSTS sends browsers
// there). Never for a .localhost name: it would hold for every port, apps' too.
func (d dashboard) hstsFor(host string) bool {
	return d.hsts > 0 && !localName(host) && (d.httpsPort == "" || d.httpsPort == "443")
}

// sendHome redirects a request for a plain-HTTP DASHBOARD_URL's host there: the same
// page, or for a form, the dashboard's start page (a browser would resend it without
// its origin, which the API refuses). One that DASHBOARD_URL itself points at (the
// edge's own HTTP port) isn't served.
func (d dashboard) sendHome(w http.ResponseWriter, r *http.Request) {
	u, _ := url.Parse(d.home)
	port := u.Port()
	if port == "" {
		port = "80"
	}
	switch {
	case r.TLS == nil && port == d.httpPort:
		http.Error(w, "The dashboard isn't available at this address.", http.StatusServiceUnavailable)
	case r.Method != http.MethodGet && r.Method != http.MethodHead:
		http.Redirect(w, r, d.home+"/", http.StatusSeeOther)
	default:
		http.Redirect(w, r, d.home+r.URL.RequestURI(), http.StatusTemporaryRedirect)
	}
}

// httpsURL is the HTTPS URL of a path on host, served on port.
func httpsURL(host, port, path string) string {
	if port != "" && port != "443" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return "https://" + host + path
}

// hostOnly is a Host header lowercased, without its port or a trailing dot.
func hostOnly(host string) string {
	host = strings.ToLower(host)
	if i := strings.LastIndexByte(host, ':'); i >= 0 && !strings.Contains(host[i:], "]") {
		host = host[:i]
	}
	return strings.TrimSuffix(strings.Trim(host, "[]"), ".")
}
