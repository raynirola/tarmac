package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGuardAndClientIP(t *testing.T) {
	old := dashboardHosts
	dashboardHosts = parseHosts("tarmac.local")
	defer func() { dashboardHosts = old }()
	ok := guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(clientIP(r))) }))
	for _, c := range []struct{ host, remote, xff, code, ip string }{
		{"localhost:8080", "127.0.0.1:1", "", "200", "127.0.0.1"},
		{"tarmac.local", "127.0.0.1:1", "203.0.113.1, 192.168.1.9", "200", "192.168.1.9"},
		{"TARMAC.local.", "127.0.0.1:1", "192.168.1.9", "200", "192.168.1.9"},
		{"tarmac.local", "192.168.1.5:1", "10.0.0.1", "200", "192.168.1.5"}, // not via the edge: its own address
		{"localhost", "127.0.0.1:1", "10.0.0.1", "200", "127.0.0.1"},        // localhost ignores the header
		{"tarmac.local", "127.0.0.1:1", "not-an-ip", "200", "127.0.0.1"},
		{"evil.example", "127.0.0.1:1", "", "403", ""},
		{"192.168.1.20:8080", "127.0.0.1:1", "", "403", ""},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host, r.RemoteAddr = c.host, c.remote
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		w := httptest.NewRecorder()
		ok.ServeHTTP(w, r)
		if code := w.Code; (code == 200) != (c.code == "200") {
			t.Errorf("%s: status %d, want %s", c.host, code, c.code)
		}
		if c.code == "200" && w.Body.String() != c.ip {
			t.Errorf("%s via %s (%q): client %q, want %q", c.host, c.remote, c.xff, w.Body.String(), c.ip)
		}
	}
}
