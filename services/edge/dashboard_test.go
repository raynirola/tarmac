package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDashboardHostsGoToTheAPI(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "api "+r.Host+" "+r.Header.Get("X-Forwarded-For"))
	}))
	defer api.Close()
	apps := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "apps") })
	h := withDashboard(dashboardHosts(" Tarmac.local., other.test"), strings.TrimPrefix(api.URL, "http://"), apps)
	for host, want := range map[string]string{
		"tarmac.local":       "api tarmac.local 192.0.2.7",
		"TARMAC.LOCAL:80":    "api TARMAC.LOCAL:80 192.0.2.7",
		"other.test":         "api other.test 192.0.2.7",
		"web-shop.localhost": "apps",
		"tarmac.localhost":   "apps",
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host, r.RemoteAddr = host, "192.0.2.7:5555"
		r.Header.Set("X-Forwarded-For", "203.0.113.1") // a client's claim, not kept
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if got := w.Body.String(); got != want {
			t.Errorf("%s: got %q, want %q", host, got, want)
		}
	}
	if withDashboard(dashboardHosts(""), "x", apps) == nil {
		t.Error("no hosts should leave apps as they are")
	}
}
