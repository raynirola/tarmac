// Tests of when a GitHub sign-in link that a password reset unconfirmed signs in again.

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestIdentityRule checks that a confirmed link signs in, and an unconfirmed one only
// once its owner is signed in or GitHub vouches for the account's confirmed email.
func TestIdentityRule(t *testing.T) {
	owner := User{ID: "usr_1", Email: "ann@example.com", EmailVerified: true}
	unconfirmedEmail := User{ID: "usr_1", Email: "ann@example.com"}
	other := User{ID: "usr_2", Email: "bob@example.com", EmailVerified: true}
	for _, c := range []struct {
		name        string
		confirmed   bool
		u           User
		githubEmail string
		current     *User
		want        identityStep
	}{
		{"confirmed link", true, owner, "someone@else.com", nil, identitySignsIn},
		{"confirmed link, email unconfirmed", true, unconfirmedEmail, "", nil, identitySignsIn},
		{"unconfirmed, GitHub email differs", false, owner, "ann@work.example", nil, identityNeedsPassword},
		{"unconfirmed, no GitHub email", false, owner, "", nil, identityNeedsPassword},
		{"unconfirmed, GitHub email matches", false, owner, "Ann@Example.com", nil, identityConfirms},
		{"unconfirmed, a variant of the email", false, owner, "ann+x@example.com", nil, identityNeedsPassword},
		{"unconfirmed, matching email the account never confirmed", false, unconfirmedEmail, "ann@example.com", nil, identityNeedsPassword},
		{"unconfirmed, owner signed in", false, owner, "ann@work.example", &owner, identityConfirms},
		{"unconfirmed, someone else signed in", false, owner, "ann@work.example", &other, identityNeedsPassword},
	} {
		if got := identityRule(c.confirmed, c.u, c.githubEmail, c.current); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// TestUnconfirmIdentities checks that a reset marks the links unconfirmed rather than
// deleting them.
func TestUnconfirmIdentities(t *testing.T) {
	db := &fakeAccountDB{}
	if err := unconfirmIdentities(context.Background(), db, "usr_1"); err != nil {
		t.Fatal(err)
	}
	if len(db.sql) != 1 || !strings.HasPrefix(db.sql[0], "UPDATE user_identities SET confirmed = false WHERE user_id = $1") {
		t.Errorf("statements %q", db.sql)
	}
}

// TestPendingIdentityBrowser checks that only the browser that signed in with GitHub
// can confirm the link with the password, and only until it expires.
func TestPendingIdentityBrowser(t *testing.T) {
	s := &server{}
	s.oauthStates.Store("n1", identityConfirmation{userID: "usr_1", subject: "42", login: "ann", expires: time.Now().Add(time.Minute)})
	s.oauthStates.Store("n2", identityConfirmation{userID: "usr_1", subject: "42", login: "ann", expires: time.Now().Add(-time.Minute)})
	req := func(cookie string) *http.Request {
		r := httptest.NewRequest("GET", "/login", nil)
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: confirmIdentityCookie, Value: cookie})
		}
		return r
	}
	if got := s.pendingIdentityLogin(req("n1")); got != "ann" {
		t.Errorf("the browser with the cookie: %q", got)
	}
	for _, c := range []string{"", "n2", "unknown"} {
		if got := s.pendingIdentityLogin(req(c)); got != "" {
			t.Errorf("cookie %q: %q, want nothing to confirm", c, got)
		}
	}
	// Signing in as someone else uses it up without confirming anything.
	w := httptest.NewRecorder()
	if _, _, ok := s.pendingIdentityFor(w, req("n1"), User{ID: "usr_2"}); ok {
		t.Error("someone else's sign-in may not confirm the link")
	}
	if _, ok := s.oauthStates.Load("n1"); ok {
		t.Error("the pending confirmation should be used up")
	}
}

// TestConfirmPendingIdentityAsks checks that signing in doesn't confirm the link by
// itself: the confirmation page asks, and answering anything but "keep" leaves the link
// unconfirmed (no database write) and uses the question up.
func TestConfirmPendingIdentityAsks(t *testing.T) {
	s := &server{}
	s.oauthStates.Store("n1", identityConfirmation{userID: "usr_1", subject: "42", login: "ann", next: "/projects",
		expires: time.Now().Add(time.Minute)})
	signedIn := func(method, body string) *http.Request {
		r := httptest.NewRequest(method, identityConfirmPath, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.AddCookie(&http.Cookie{Name: confirmIdentityCookie, Value: "n1"})
		return r.WithContext(context.WithValue(r.Context(), principalKey, principal{User: User{ID: "usr_1"}}))
	}
	w := httptest.NewRecorder()
	s.pageConfirmPendingIdentity(w, signedIn("GET", ""))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Keep signing in with GitHub as ann") {
		t.Fatalf("page: %d %.200s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	s.actionConfirmPendingIdentity(w, signedIn("POST", "keep=no"))
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/projects" {
		t.Errorf("not now: %d to %q", w.Code, w.Header().Get("Location"))
	}
	if _, ok := s.oauthStates.Load("n1"); ok {
		t.Error("the question should be used up")
	}
}

// TestCookiesHostOnly checks that every dashboard cookie, the GitHub ones too, is a
// __Host- cookie for / over HTTPS.
func TestCookiesHostOnly(t *testing.T) {
	r := httptest.NewRequest("GET", "https://tarmac.example.com/github/callback", nil)
	for _, name := range []string{oauthStateCookie, confirmIdentityCookie, sessionCookie, pendingCookie} {
		w := httptest.NewRecorder()
		setCookie(w, r, &http.Cookie{Name: name, Value: "v"})
		c := w.Result().Cookies()[0]
		if c.Name != "__Host-"+name || c.Path != "/" || !c.Secure || c.Domain != "" {
			t.Errorf("%s: %+v", name, c)
		}
	}
}

// TestCookieIsolation checks that apps may not be served under the dashboard's
// registrable domain, while names under a public suffix (localhost) are each their own.
func TestCookieIsolation(t *testing.T) {
	for _, c := range []struct {
		apps      string
		dashboard []string
		ok        bool
	}{
		{"localhost", []string{"tarmac.localhost"}, true},
		{"apps.example.net", []string{"tarmac.example.com"}, true},
		{"example-apps.com", []string{"tarmac.example.com", "tarmac.local"}, true},
		{"apps.example.com", []string{"tarmac.example.com"}, false},
		{"example.com", []string{"dash.example.com"}, false},
		{"apps.example.co.uk", []string{"tarmac.local", "tarmac.example.co.uk"}, false},
		{"apps.example.com", []string{"127.0.0.1"}, true},
	} {
		if err := checkCookieIsolation(c.apps, c.dashboard); (err == nil) != c.ok {
			t.Errorf("apps %s, dashboard %v: %v", c.apps, c.dashboard, err)
		}
	}
}
