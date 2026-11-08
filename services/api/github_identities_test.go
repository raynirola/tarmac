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
	s.confirmPendingIdentity(w, req("n1"), User{ID: "usr_2"})
	if _, ok := s.oauthStates.Load("n1"); ok {
		t.Error("the pending confirmation should be used up")
	}
}
