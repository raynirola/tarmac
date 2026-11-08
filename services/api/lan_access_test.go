package main

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// withLAN sets DASHBOARD_HOSTS to tarmac.local, the dashboard's host to
// tarmac.localhost and EDGE_SECRET to secret for the test.
func withLAN(t *testing.T, secret string) {
	oldHosts, oldHost, oldSecret := dashboardHosts, dashboardHost, edgeSecret
	dashboardHosts, dashboardHost, edgeSecret = parseHosts("tarmac.local"), "tarmac.localhost", secret
	t.Cleanup(func() { dashboardHosts, dashboardHost, edgeSecret = oldHosts, oldHost, oldSecret })
}

func TestGuardAndClientIP(t *testing.T) {
	withLAN(t, "s3cret")
	ok := guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(clientIP(r))) }))
	// proto is the scheme the request came over: "https" through the edge (with its
	// secret, X-Forwarded-Proto), or directly over TLS without it.
	for _, c := range []struct{ host, remote, xff, edge, proto, code, ip string }{
		{"localhost:8080", "127.0.0.1:1", "", "", "", "200", "127.0.0.1"},
		{"tarmac.localhost:8080", "127.0.0.1:1", "", "", "", "200", "127.0.0.1"},
		{"tarmac.local", "127.0.0.1:1", "203.0.113.1, 192.168.1.9", "s3cret", "https", "200", "192.168.1.9"},
		{"TARMAC.local.", "127.0.0.1:1", "192.168.1.9", "s3cret", "https", "200", "192.168.1.9"},
		{"tarmac.local", "127.0.0.1:1", "10.0.0.1", "", "https", "200", "127.0.0.1"},      // not from the edge: its own address
		{"tarmac.local", "127.0.0.1:1", "10.0.0.1", "wrong", "https", "200", "127.0.0.1"}, // nor with the wrong secret
		{"tarmac.local", "192.168.1.5:1", "10.0.0.1", "", "https", "200", "192.168.1.5"},  // nor from elsewhere
		{"localhost", "127.0.0.1:1", "10.0.0.1", "", "", "200", "127.0.0.1"},              // localhost ignores the header
		{"tarmac.local", "127.0.0.1:1", "not-an-ip", "s3cret", "https", "200", "127.0.0.1"},
		{"tarmac.local", "127.0.0.1:1", "", "s3cret", "", "403", ""}, // a LAN name only over HTTPS
		{"tarmac.local:8080", "192.168.1.5:1", "", "", "", "403", ""},
		{"evil.example", "127.0.0.1:1", "", "", "", "403", ""},
		{"192.168.1.20:8080", "127.0.0.1:1", "", "", "", "403", ""},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host, r.RemoteAddr = c.host, c.remote
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if c.edge != "" {
			r.Header.Set(edgeHeader, c.edge)
		}
		if c.proto == "https" {
			if c.edge == "s3cret" {
				r.Header.Set("X-Forwarded-Proto", "https")
			} else {
				r.TLS = &tls.ConnectionState{}
			}
		}
		w := httptest.NewRecorder()
		ok.ServeHTTP(w, r)
		if code := w.Code; (code == 200) != (c.code == "200") {
			t.Errorf("%s: status %d, want %s", c.host, code, c.code)
		}
		if c.code == "200" && w.Body.String() != c.ip {
			t.Errorf("%s via %s (%q, %q): client %q, want %q", c.host, c.remote, c.xff, c.edge, w.Body.String(), c.ip)
		}
	}
}

// TestNoEdgeSecretTrustsNothing checks that without EDGE_SECRET no forwarded header is
// trusted, even one that claims to be from the edge.
func TestNoEdgeSecretTrustsNothing(t *testing.T) {
	withLAN(t, "")
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Host, r.RemoteAddr = "tarmac.local", "127.0.0.1:1"
	r.Header.Set("X-Forwarded-For", "10.0.0.1")
	r.Header.Set("X-Forwarded-Proto", "https")
	r.Header.Set(edgeHeader, "")
	if fromEdge(r) || clientIP(r) != "127.0.0.1" || secureRequest(r) {
		t.Error("forwarded headers trusted without a secret")
	}
}

// TestCookiesFollowTheScheme checks that cookies over HTTPS (direct, or forwarded by the
// edge) are Secure with a __Host- prefix and Path=/, and that those over plain HTTP,
// or a forwarded scheme without the edge's secret, are not.
func TestCookiesFollowTheScheme(t *testing.T) {
	withLAN(t, "s3cret")
	for _, c := range []struct {
		name        string
		tls         bool
		proto, edge string
		cookie      string
		secure      bool
	}{
		{"plain", false, "", "", "tarmac_session", false},
		{"direct https", true, "", "", "__Host-tarmac_session", true},
		{"edge https", false, "https", "s3cret", "__Host-tarmac_session", true},
		{"edge http", false, "http", "s3cret", "tarmac_session", false},
		{"claimed https", false, "https", "guess", "tarmac_session", false},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		if c.tls {
			r.TLS = &tls.ConnectionState{}
		}
		if c.proto != "" {
			r.Header.Set("X-Forwarded-Proto", c.proto)
		}
		if c.edge != "" {
			r.Header.Set(edgeHeader, c.edge)
		}
		w := httptest.NewRecorder()
		setCookie(w, r, &http.Cookie{Name: sessionCookie, Value: "v", Path: "/github"})
		got := w.Result().Cookies()
		if len(got) != 1 || got[0].Name != c.cookie || got[0].Secure != c.secure || got[0].Domain != "" || got[0].Path != "/" {
			t.Errorf("%s: set %+v, want %s secure=%v", c.name, got, c.cookie, c.secure)
		}
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "plain"})
		r.AddCookie(&http.Cookie{Name: "__Host-" + sessionCookie, Value: "host"})
		r.AddCookie(&http.Cookie{Name: "__Secure-" + sessionCookie, Value: "secure"})
		want := map[string]string{"tarmac_session": "plain", "__Host-tarmac_session": "host"}[c.cookie]
		if v, ok := requestCookie(r, sessionCookie); !ok || v != want {
			t.Errorf("%s: read %q, want %q", c.name, v, want)
		}
	}
}

// TestLoopbackRedirect checks that browser requests to the API's loopback address go to
// the dashboard's own host, while API calls, webhooks and health checks stay.
func TestLoopbackRedirect(t *testing.T) {
	for _, c := range []struct {
		dashboard, host, path, auth, to string
	}{
		{"http://tarmac.localhost:8080", "localhost:8080", "/p/web?tab=logs", "", "http://tarmac.localhost:8080/p/web?tab=logs"},
		{"http://tarmac.localhost:8080/", "127.0.0.1:8080", "/login", "", "http://tarmac.localhost:8080/login"},
		{"http://tarmac.localhost:8080", "[::1]:8080", "/", "", "http://tarmac.localhost:8080/"},
		{"http://tarmac.localhost:8080", "localhost:8080", "/github/callback?code=1&state=2", "", "http://tarmac.localhost:8080/github/callback?code=1&state=2"},
		{"http://tarmac.localhost:8080", "localhost:8080", "/v1/projects", "", ""},
		{"http://tarmac.localhost:8080", "localhost:8080", "/webhooks/github", "", ""},
		{"http://tarmac.localhost:8080", "localhost:8080", "/healthz", "", ""},
		{"http://tarmac.localhost:8080", "localhost:8080", "/login", "Bearer x", ""},
		{"http://tarmac.localhost:8080", "tarmac.localhost:8080", "/login", "", ""},
		{"http://tarmac.localhost:8080", "tarmac.local", "/login", "", ""},
		{"http://localhost:8080", "localhost:8080", "/login", "", ""},
	} {
		r := httptest.NewRequest(http.MethodGet, c.path, nil)
		r.Host = c.host
		if c.auth != "" {
			r.Header.Set("Authorization", c.auth)
		}
		to, status, ok := loopbackRedirect(c.dashboard, r)
		if ok != (c.to != "") || to != c.to || ok && status != http.StatusTemporaryRedirect {
			t.Errorf("%s%s on %s: %q, %d, %v; want %q", c.host, c.path, c.dashboard, to, status, ok, c.to)
		}
	}
}

// TestLoopbackFormRedirect checks that a form sent from a dashboard page still open on
// localhost is sent, as a GET, to that page on the dashboard's host: a browser resends
// a 307'd form without its origin, which guard refuses.
func TestLoopbackFormRedirect(t *testing.T) {
	for referer, want := range map[string]string{
		"http://localhost:8080/p/web?tab=vars": "http://tarmac.localhost:8080/p/web",
		"http://localhost:8080//evil.example":  "http://tarmac.localhost:8080/",
		"http://localhost:8080/%09/x":          "http://tarmac.localhost:8080/",
		"":                                     "http://tarmac.localhost:8080/",
	} {
		r := httptest.NewRequest(http.MethodPost, "/p/web/variables", nil)
		r.Host = "localhost:8080"
		if referer != "" {
			r.Header.Set("Referer", referer)
		}
		to, status, ok := loopbackRedirect("http://tarmac.localhost:8080", r)
		if !ok || status != http.StatusSeeOther || to != want {
			t.Errorf("from %q: %q, %d, %v; want %q", referer, to, status, ok, want)
		}
	}
}

// TestOnDashboardHostSignsOut checks that the dashboard's cookies that came to the
// loopback address are removed with the redirect.
func TestOnDashboardHostSignsOut(t *testing.T) {
	s := &server{dashboardURL: "http://tarmac.localhost:8080"}
	h := s.onDashboardHost(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("next")) }))
	r := httptest.NewRequest(http.MethodGet, "/workspace", nil)
	r.Host = "localhost:8080"
	r.AddCookie(&http.Cookie{Name: workspaceCookie, Value: "acme"})
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "tms_x"})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusTemporaryRedirect || w.Header().Get("Location") != "http://tarmac.localhost:8080/workspace" {
		t.Fatalf("got %d to %q", w.Code, w.Header().Get("Location"))
	}
	removed := map[string]bool{}
	for _, c := range w.Result().Cookies() {
		removed[c.Name] = c.Value == "" && c.MaxAge < 0
	}
	if !removed[workspaceCookie] || !removed[sessionCookie] {
		t.Errorf("cookies not removed: %v", w.Header().Values("Set-Cookie"))
	}

	r = httptest.NewRequest(http.MethodPost, "/logout", nil)
	r.Host = "localhost:8080"
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusSeeOther || len(w.Result().Cookies()) != 0 {
		t.Errorf("form: %d, %v", w.Code, w.Header().Values("Set-Cookie"))
	}
}

// TestSessionScope checks that a session counts only on the scheme and host it was made
// on, and that on a loopback name no session cookie signs anyone in, on any path,
// while the dashboard has a host of its own.
func TestSessionScope(t *testing.T) {
	withLAN(t, "s3cret")
	for _, c := range []struct {
		host, path, proto, edge string
		tls                     bool
		scope                   string
	}{
		{"tarmac.localhost:8080", "/", "", "", false, "http://tarmac.localhost"},
		{"Tarmac.Localhost.:8080", "/v1/me", "", "", false, "http://tarmac.localhost"},
		{"tarmac.localhost", "/", "https", "s3cret", false, "https://tarmac.localhost"},
		{"tarmac.local", "/", "https", "s3cret", false, "https://tarmac.local"},
		{"tarmac.local", "/", "https", "guess", false, "http://tarmac.local"}, // a claim without the secret: plain
		{"tarmac.localhost", "/", "", "", true, "https://tarmac.localhost"},
		{"localhost:8080", "/v1/me", "", "", false, ""},
		{"127.0.0.1:8080", "/v1/stream", "", "", false, ""},
		{"[::1]:8080", "/", "", "", false, ""},
	} {
		r := httptest.NewRequest(http.MethodGet, c.path, nil)
		r.Host = c.host
		if c.tls {
			r.TLS = &tls.ConnectionState{}
		}
		if c.proto != "" {
			r.Header.Set("X-Forwarded-Proto", c.proto)
			r.Header.Set(edgeHeader, c.edge)
		}
		scope, ok := sessionScope(r)
		if scope != c.scope || ok != (c.scope != "") {
			t.Errorf("%s%s (%q via %q): %q, %v; want %q", c.host, c.path, c.proto, c.edge, scope, ok, c.scope)
		}
		r.AddCookie(&http.Cookie{Name: cookieName(r, sessionCookie), Value: "tms_x"})
		got, want := requestSession(r), ""
		if c.scope != "" {
			want = c.scope + " tms_x"
		}
		if got != want {
			t.Errorf("%s%s: session %q, want %q", c.host, c.path, got, want)
		}
	}
	// One made on one host or scheme is a different session on another.
	a, b := hashSecret(boundSession("http://tarmac.localhost", "tms_x")), hashSecret(boundSession("https://tarmac.localhost", "tms_x"))
	if a == b || a == hashSecret("tms_x") {
		t.Error("sessions aren't bound to their scheme and host")
	}
	// With the dashboard on localhost itself, sessions work there.
	dashboardHost = "localhost"
	r := httptest.NewRequest(http.MethodGet, "/v1/me", nil)
	r.Host = "localhost:8080"
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "tms_x"})
	if got := requestSession(r); got != "http://localhost tms_x" {
		t.Errorf("dashboard on localhost: %q", got)
	}
}

// TestSignInOnlyWhereSessionsCount checks that nobody is signed in on a loopback name
// while the dashboard has a host of its own: no session, no cookie.
func TestSignInOnlyWhereSessionsCount(t *testing.T) {
	withLAN(t, "")
	s := &server{dashboardURL: "http://tarmac.localhost:8080"}
	r := httptest.NewRequest(http.MethodPost, "/login", nil)
	r.Host = "localhost:8080"
	w := httptest.NewRecorder()
	if err := s.startSession(w, r, User{ID: "u"}); err == nil || len(w.Result().Cookies()) != 0 {
		t.Errorf("signed in on localhost: %v, %v", err, w.Header().Values("Set-Cookie"))
	}
}

// TestGitHubCallbackPerAddress checks that a GitHub flow returns to the dashboard
// address it started at (DASHBOARD_URL, or a DASHBOARD_HOSTS name over HTTPS), and isn't
// started anywhere else.
func TestGitHubCallbackPerAddress(t *testing.T) {
	withLAN(t, "s3cret")
	for _, c := range []struct {
		dashboard, host, proto, callback string
	}{
		{"http://tarmac.localhost:8080", "tarmac.localhost:8080", "", "http://tarmac.localhost:8080/github/callback"},
		{"http://tarmac.localhost:8080", "tarmac.local", "https", "https://tarmac.local/github/callback"},
		{"https://tarmac.localhost", "tarmac.localhost", "https", "https://tarmac.localhost/github/callback"},
		{"http://tarmac.localhost:8080", "tarmac.localhost", "https", ""}, // not the dashboard's own origin
		{"http://tarmac.localhost:8080", "tarmac.local", "", ""},          // a LAN name over plain HTTP
		{"https://tarmac.localhost", "tarmac.localhost:8080", "", ""},     // plain HTTP for an HTTPS dashboard
		{"http://tarmac.localhost:8080", "evil.example", "https", ""},     // not a dashboard address
	} {
		r := httptest.NewRequest(http.MethodGet, "/login/github", nil)
		r.Host = c.host
		if c.proto != "" {
			r.Header.Set("X-Forwarded-Proto", c.proto)
			r.Header.Set(edgeHeader, "s3cret")
		}
		s := &server{dashboardURL: c.dashboard, github: &githubApp{web: "https://github.com", clientID: "Iv1.test"}}
		w := httptest.NewRecorder()
		s.startOAuth(w, r, oauthState{purpose: "login"})
		if c.callback == "" {
			if w.Code != http.StatusBadRequest || len(w.Result().Cookies()) != 0 {
				t.Errorf("%s at %s (%s): %d, %v; want refused", c.dashboard, c.host, c.proto, w.Code, w.Header().Values("Set-Cookie"))
			}
			continue
		}
		loc, _ := url.Parse(w.Header().Get("Location"))
		if w.Code != http.StatusSeeOther || loc == nil || loc.Query().Get("redirect_uri") != c.callback {
			t.Errorf("%s at %s (%s): %d to %s; want redirect_uri %s", c.dashboard, c.host, c.proto, w.Code, w.Header().Get("Location"), c.callback)
			continue
		}
		v, _ := s.oauthStates.Load(loc.Query().Get("state"))
		if st, _ := v.(oauthState); st.redirect != c.callback {
			t.Errorf("%s at %s: the flow remembers %q, want %q (the code exchange must match)", c.dashboard, c.host, st.redirect, c.callback)
		}
	}
}

// TestPublishAddress checks that apps' ports are only ever published on an IPv4
// loopback address here.
func TestPublishAddress(t *testing.T) {
	for v, want := range map[string]string{
		"": "127.0.0.1", "127.0.0.2": "127.0.0.2", "127.1.2.3": "127.1.2.3",
		"::1": "127.0.0.1", "0.0.0.0": "127.0.0.1", "192.168.1.20": "127.0.0.1", "localhost": "127.0.0.1",
	} {
		if got := publishAddress(v); got != want {
			t.Errorf("publishAddress(%q) = %q, want %q", v, got, want)
		}
	}
	old := localPublishIP
	localPublishIP = "127.0.0.2"
	t.Cleanup(func() { localPublishIP = old })
	if got := hostPortAddr(fleet.node(localNode), 20001); got != "127.0.0.2:20001" {
		t.Errorf("hostPortAddr = %q", got)
	}
	if got := publishIP(&node{ID: "node-1", Address: "192.168.64.2"}); got != "192.168.64.2" {
		t.Errorf("remote publishIP = %q", got)
	}
}

// TestPlatformLabel checks that no app gets the dashboard's host as its generated domain.
func TestPlatformLabel(t *testing.T) {
	platform := platformHosts("http://tarmac.localhost:8080")
	if !platformLabel("tarmac", "localhost", platform) {
		t.Error("tarmac.localhost is the dashboard's")
	}
	if platformLabel("web-tarmac", "localhost", platform) || platformLabel("tarmac", "apps.localhost", platform) {
		t.Error("other labels are free")
	}
}
