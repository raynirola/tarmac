package main

import (
	"crypto/tls"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDashboardHostsGoToTheAPI(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "api "+r.Host+" "+r.Header.Get("X-Forwarded-For")+" "+r.Header.Get("X-Forwarded-Proto")+" "+r.Header.Get(edgeHeader))
	}))
	defer api.Close()
	apps := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "apps") })
	d := dashboard{hosts: dashboardHosts(" Tarmac.local., other.test"), upstream: strings.TrimPrefix(api.URL, "http://"), secret: "s3cret"}
	h := withDashboard(d, apps)
	for host, want := range map[string]string{
		"tarmac.local":       "api tarmac.local 192.0.2.7 https s3cret",
		"TARMAC.LOCAL:443":   "api TARMAC.LOCAL:443 192.0.2.7 https s3cret",
		"other.test":         "api other.test 192.0.2.7 https s3cret",
		"web-shop.localhost": "apps",
		"tarmac.localhost":   "apps",
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host, r.RemoteAddr, r.TLS = host, "192.0.2.7:5555", &tls.ConnectionState{}
		r.Header.Set("X-Forwarded-For", "203.0.113.1") // a client's claim, not kept
		r.Header.Set(edgeHeader, "guess")              // nor this
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if got := w.Body.String(); got != want {
			t.Errorf("%s: got %q, want %q", host, got, want)
		}
	}
	if withDashboard(dashboard{hosts: dashboardHosts("")}, apps) == nil {
		t.Error("no hosts should leave apps as they are")
	}
}

// TestDashboardOnlyOverHTTPS checks that plain HTTP to a dashboard host is redirected
// to HTTPS, and that without a secret the dashboard isn't served, nor are its hosts
// handed to apps.
func TestDashboardOnlyOverHTTPS(t *testing.T) {
	apps := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "apps") })
	for _, c := range []struct {
		port, secret, host string
		code               int
		location           string
	}{
		{"443", "s", "tarmac.local", http.StatusTemporaryRedirect, "https://tarmac.local/p/x?y=1"},
		{"8443", "s", "Tarmac.Local:80", http.StatusTemporaryRedirect, "https://tarmac.local:8443/p/x?y=1"},
		{"443", "", "tarmac.local", http.StatusServiceUnavailable, ""},
		{"443", "", "shop.localhost", http.StatusOK, ""},
	} {
		h := withDashboard(dashboard{hosts: dashboardHosts("tarmac.local"), upstream: "127.0.0.1:1", secret: c.secret, httpsPort: c.port}, apps)
		r := httptest.NewRequest(http.MethodPost, "/p/x?y=1", nil)
		r.Host = c.host
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.code || w.Header().Get("Location") != c.location {
			t.Errorf("%+v: %d to %q", c, w.Code, w.Header().Get("Location"))
		}
	}
}

// TestAddDashboardURL checks that an https DASHBOARD_URL's host is served here, a plain
// HTTP one's is sent to it, and localhost and IP addresses are left alone.
func TestAddDashboardURL(t *testing.T) {
	d := dashboard{hosts: dashboardHosts("tarmac.local")}
	for _, u := range []string{"http://localhost:8080", "http://127.0.0.1:8080", "https://Dash.Example.com/", "https://Tarmac.Localhost"} {
		d.addURL(u)
	}
	got := slices.Sorted(maps.Keys(d.hosts))
	if want := []string{"dash.example.com", "tarmac.local", "tarmac.localhost"}; !slices.Equal(got, want) || d.home != "" {
		t.Errorf("hosts = %v (home %q), want %v", got, d.home, want)
	}
	d = dashboard{hosts: dashboardHosts("")}
	d.addURL("http://Tarmac.Localhost:8080/")
	if len(d.hosts) != 0 || d.home != "http://Tarmac.Localhost:8080" || d.homeHost != "tarmac.localhost" || !d.owns("tarmac.localhost") || d.owns("") {
		t.Errorf("plain HTTP: %+v", d)
	}
	if portOf(":443") != "443" || portOf("0.0.0.0:8443") != "8443" {
		t.Error("portOf")
	}
}

// TestNewDashboard checks the dashboard's settings from the environment: EDGE_SECRET is
// only sent to a loopback upstream, and HSTS lasts a year unless set.
func TestNewDashboard(t *testing.T) {
	for _, c := range []struct {
		upstream, secret string
	}{
		{"", "s"}, // API_ADDR's default
		{"127.0.0.1:8080", "s"},
		{"localhost:8080", "s"},
		{"[::1]:8080", "s"},
		{":8080", "s"},
		{"192.168.1.20:8080", ""},
		{"api.example.com:8080", ""},
		{"not an address", ""},
	} {
		env := map[string]string{"EDGE_SECRET": "s", "DASHBOARD_UPSTREAM": c.upstream, "DASHBOARD_HOSTS": "tarmac.local"}
		d := newDashboard(func(k string) string { return env[k] }, ":80", ":443")
		if d.secret != c.secret {
			t.Errorf("upstream %q: secret %q, want %q", c.upstream, d.secret, c.secret)
		}
		if d.hsts != 365*24*time.Hour || d.httpPort != "80" || d.httpsPort != "443" || d.homeHost != "tarmac.localhost" || !d.hosts["tarmac.local"] {
			t.Errorf("upstream %q: %+v", c.upstream, d)
		}
	}
	d := newDashboard(func(k string) string { return map[string]string{"DASHBOARD_HSTS_MAX_AGE": "0s"}[k] }, ":80", ":443")
	if d.hsts != 0 {
		t.Errorf("DASHBOARD_HSTS_MAX_AGE=0s: %v", d.hsts)
	}
}

// TestDashboardURLHost checks requests for a plain-HTTP DASHBOARD_URL's host: sent
// there over either scheme (forms to its start page), never to an app routed under the
// same name, and not redirected back to the edge's own HTTP port.
func TestDashboardURLHost(t *testing.T) {
	apps := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "app tarmac") })
	for _, c := range []struct {
		home, method, target string
		tls                  bool
		code                 int
		location             string
	}{
		{"http://tarmac.localhost:8080", http.MethodGet, "/p/x?y=1", true, http.StatusTemporaryRedirect, "http://tarmac.localhost:8080/p/x?y=1"},
		{"http://tarmac.localhost:8080", http.MethodGet, "/github/callback?code=1", false, http.StatusTemporaryRedirect, "http://tarmac.localhost:8080/github/callback?code=1"},
		{"http://tarmac.localhost:8080", http.MethodPost, "/p/x/deploy", true, http.StatusSeeOther, "http://tarmac.localhost:8080/"},
		{"http://tarmac.localhost", http.MethodGet, "/", false, http.StatusServiceUnavailable, ""},
		{"http://tarmac.localhost", http.MethodGet, "/", true, http.StatusTemporaryRedirect, "http://tarmac.localhost/"},
	} {
		d := dashboard{hosts: dashboardHosts(""), secret: "s", upstream: "127.0.0.1:1", httpsPort: "443", httpPort: "80"}
		d.addURL(c.home)
		r := httptest.NewRequest(c.method, c.target, nil)
		r.Host, r.RemoteAddr = "Tarmac.localhost", "127.0.0.1:5555"
		if c.tls {
			r.TLS = &tls.ConnectionState{}
		}
		w := httptest.NewRecorder()
		withDashboard(d, apps).ServeHTTP(w, r)
		if w.Code != c.code || w.Header().Get("Location") != c.location || strings.Contains(w.Body.String(), "app") {
			t.Errorf("%+v: %d to %q: %q", c, w.Code, w.Header().Get("Location"), w.Body.String())
		}
	}
}

// TestLocalNamesOnlyFromHere checks that a .localhost dashboard host is only served to
// this machine (a client elsewhere could only reach it by naming it), and that only
// network names get HSTS.
func TestLocalNamesOnlyFromHere(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "api") }))
	defer api.Close()
	apps := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "app") })
	d := dashboard{hosts: dashboardHosts("tarmac.local"), upstream: strings.TrimPrefix(api.URL, "http://"), secret: "s",
		httpsPort: "443", hsts: 365 * 24 * time.Hour}
	d.addURL("https://tarmac.localhost")
	for _, c := range []struct {
		host, remote string
		code         int
		hsts         string
	}{
		{"tarmac.localhost", "127.0.0.1:1", http.StatusOK, ""},
		{"tarmac.localhost", "[::1]:1", http.StatusOK, ""},
		{"tarmac.localhost", "192.168.1.9:1", http.StatusServiceUnavailable, ""},
		{"tarmac.local", "192.168.1.9:1", http.StatusOK, "max-age=31536000"},
		{"tarmac.local", "127.0.0.1:1", http.StatusOK, "max-age=31536000"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host, r.RemoteAddr, r.TLS = c.host, c.remote, &tls.ConnectionState{}
		w := httptest.NewRecorder()
		withDashboard(d, apps).ServeHTTP(w, r)
		if w.Code != c.code || w.Header().Get("Strict-Transport-Security") != c.hsts || w.Body.String() == "app" {
			t.Errorf("%s from %s: %d, HSTS %q, %q", c.host, c.remote, w.Code, w.Header().Get("Strict-Transport-Security"), w.Body.String())
		}
	}
	d.httpsPort = "8443" // HSTS would send browsers to 443, where nothing answers
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Host, r.RemoteAddr, r.TLS = "tarmac.local", "192.168.1.9:1", &tls.ConnectionState{}
	w := httptest.NewRecorder()
	withDashboard(d, apps).ServeHTTP(w, r)
	if w.Header().Get("Strict-Transport-Security") != "" {
		t.Error("HSTS off the usual HTTPS port")
	}
}
