// Tests for email verification and the account checks around it: confirmation links,
// the order signup checks things in, and what an unconfirmed account may do.

package main

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestVerificationUsable checks when a confirmation link may confirm its account.
func TestVerificationUsable(t *testing.T) {
	now := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	fresh := verification{SentTo: "alice@corp.com", AccountEmail: "alice@corp.com", ExpiresAt: now.Add(time.Hour)}
	for _, c := range []struct {
		name string
		edit func(*verification)
		ok   bool
	}{
		{"fresh", func(*verification) {}, true},
		{"address case differs", func(v *verification) { v.AccountEmail = "Alice@Corp.com" }, true},
		{"used", func(v *verification) { v.Used = true }, false},
		{"expired", func(v *verification) { v.ExpiresAt = now.Add(-time.Second) }, false},
		{"expires right now", func(v *verification) { v.ExpiresAt = now }, false},
		{"account's address changed", func(v *verification) { v.AccountEmail = "mallory@evil.com" }, false},
		{"sent nowhere", func(v *verification) { v.SentTo, v.AccountEmail = "", "" }, false},
	} {
		v := fresh
		c.edit(&v)
		err := v.usable(now)
		if (err == nil) != c.ok {
			t.Errorf("%s: usable = %v, want ok %v", c.name, err, c.ok)
		}
		if err != nil && errStatus(err) != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404 (one answer whatever failed)", c.name, errStatus(err))
		}
	}
}

// TestVerifyToken checks that a confirmation token can be given alone or as its link.
func TestVerifyToken(t *testing.T) {
	for in, want := range map[string]string{
		"tmv_abc":     "tmv_abc",
		"  tmv_abc\n": "tmv_abc",
		"https://tarmac.localhost/verify/tmv_abc": "tmv_abc",
		"http://localhost:8080/verify/tmv_abc ":   "tmv_abc",
	} {
		if got := verifyToken(in); got != want {
			t.Errorf("verifyToken(%q) = %q, want %q", in, got, want)
		}
	}
	plain, hash := newSecret(verifyTokenPref)
	if !strings.HasPrefix(plain, verifyTokenPref) || hash != hashSecret(plain) || hash == plain {
		t.Errorf("a new confirmation token %q must be prefixed and stored only as its hash", plain)
	}
	if other, _ := newSecret(verifyTokenPref); other == plain {
		t.Error("two confirmation tokens are the same")
	}
}

// TestMayResend checks the hourly limit on confirmation emails.
func TestMayResend(t *testing.T) {
	for recent := 0; recent <= verifiesPerHour+1; recent++ {
		if got, want := mayResend(recent), recent < verifiesPerHour; got != want {
			t.Errorf("mayResend(%d) = %v, want %v", recent, got, want)
		}
	}
}

// TestKeepHash checks that keeping no session matches no stored session.
func TestKeepHash(t *testing.T) {
	if keepHash("") != "" {
		t.Error("keeping no session must match none")
	}
	if keepHash("tms_x") != hashSecret("tms_x") {
		t.Error("a kept session is matched by its stored hash")
	}
}

// fakeSignup is a signupStore that records the calls signUp makes.
type fakeSignup struct {
	users   bool                     // accounts exist already
	invites map[string]pendingInvite // pending invitations, by token
	taken   string                   // an email that has an account
	calls   []string
	created User
}

func (f *fakeSignup) anyUsers(context.Context) (bool, error) {
	f.calls = append(f.calls, "anyUsers")
	return f.users, nil
}

func (f *fakeSignup) pendingInvitation(_ context.Context, token string) (pendingInvite, error) {
	f.calls = append(f.calls, "pendingInvitation")
	inv, ok := f.invites[token]
	if !ok {
		return inv, errNoInvitation
	}
	return inv, nil
}

func (f *fakeSignup) createUser(_ context.Context, email, name, password string, verified bool) (User, error) {
	f.calls = append(f.calls, "createUser")
	if email == f.taken {
		return User{}, errExists
	}
	f.created = User{ID: "usr_1", Email: email, Name: name, EmailVerified: verified}
	return f.created, nil
}

func (f *fakeSignup) createWorkspace(_ context.Context, u User, name string) (Workspace, error) {
	f.calls = append(f.calls, "createWorkspace")
	return Workspace{ID: "ws_1", Name: name}, nil
}

func (f *fakeSignup) sendVerification(_ context.Context, u User) error {
	f.calls = append(f.calls, "sendVerification")
	return nil
}

// TestSignupChecksBeforeCreating checks that every reason to refuse a signup is found
// before the account exists, so a refused signup leaves nothing behind (the invite-only
// bypass), and that new accounts start unconfirmed except the first.
func TestSignupChecksBeforeCreating(t *testing.T) {
	invites := map[string]pendingInvite{"tmi_good": {Email: "alice@corp.com", Role: "developer"}}
	const pw = "long enough password"
	for _, c := range []struct {
		name       string
		users      bool
		inviteOnly bool
		req        signupRequest
		status     int      // 0: it works
		calls      []string // in order
		verified   bool
	}{
		{"bad password", true, false, signupRequest{Email: "alice@corp.com", Password: "short"}, 400, nil, false},
		{"bad email", true, false, signupRequest{Email: "nope", Password: pw}, 400, nil, false},
		{"invite-only without an invitation", true, true, signupRequest{Email: "eve@evil.com", Password: pw}, 403,
			[]string{"anyUsers"}, false},
		{"invite-only with a bogus invitation", true, true, signupRequest{Email: "eve@evil.com", Password: pw, Invite: "x"}, 404,
			[]string{"anyUsers", "pendingInvitation"}, false},
		{"open signups with a bogus invitation", true, false, signupRequest{Email: "eve@evil.com", Password: pw, Invite: "x"}, 404,
			[]string{"anyUsers", "pendingInvitation"}, false},
		{"someone else's invitation", true, true, signupRequest{Email: "eve@evil.com", Password: pw, Invite: "tmi_good"}, 403,
			[]string{"anyUsers", "pendingInvitation"}, false},
		{"email taken", true, false, signupRequest{Email: "bob@corp.com", Password: pw}, 409,
			[]string{"anyUsers", "createUser"}, false},
		{"invited: joins once confirmed", true, true, signupRequest{Email: "Alice@Corp.com", Password: pw, Invite: "tmi_good"}, 0,
			[]string{"anyUsers", "pendingInvitation", "createUser", "sendVerification"}, false},
		{"open signup: own workspace, unconfirmed", true, false, signupRequest{Email: "carol@corp.com", Password: pw}, 0,
			[]string{"anyUsers", "createUser", "createWorkspace", "sendVerification"}, false},
		{"first account, even invite-only", false, true, signupRequest{Email: "owner@corp.com", Password: pw}, 0,
			[]string{"anyUsers", "createUser", "createWorkspace"}, true},
	} {
		f := &fakeSignup{users: c.users, invites: invites, taken: "bob@corp.com"}
		u, err := signUp(context.Background(), f, c.req, c.inviteOnly)
		switch {
		case c.status == 0 && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.status != 0 && (err == nil || errStatus(err) != c.status):
			t.Errorf("%s: err %v, want status %d", c.name, err, c.status)
		}
		if !slices.Equal(f.calls, c.calls) {
			t.Errorf("%s: calls %v, want %v", c.name, f.calls, c.calls)
		}
		if c.status == 0 && u.EmailVerified != c.verified {
			t.Errorf("%s: verified %v, want %v", c.name, u.EmailVerified, c.verified)
		}
		if c.status == 0 && u.Email != strings.ToLower(c.req.Email) {
			t.Errorf("%s: email %q isn't stored lowercase", c.name, u.Email)
		}
	}
}

// TestUnconfirmedLimits checks what an unconfirmed account may not do: accept
// invitations, link GitHub (by email or signed in), invite, or create workspaces.
func TestUnconfirmedLimits(t *testing.T) {
	unconfirmed := User{ID: "usr_1", Email: "alice@corp.com"}
	confirmed := User{ID: "usr_2", Email: "bob@corp.com", EmailVerified: true}
	if err := needVerified(unconfirmed); errStatus(err) != http.StatusForbidden {
		t.Errorf("needVerified(unconfirmed) = %v, want 403", err)
	}
	if err := needVerified(confirmed); err != nil {
		t.Errorf("needVerified(confirmed) = %v", err)
	}
	if err := linkableByEmail(unconfirmed); errStatus(err) != http.StatusForbidden {
		t.Errorf("GitHub sign-in must not link an unconfirmed account by email: %v", err)
	}
	if err := linkableByEmail(confirmed); err != nil {
		t.Errorf("GitHub sign-in links a confirmed account by email: %v", err)
	}
	for _, c := range []struct {
		name                 string
		u                    User
		inviteOnly, operator bool
		memberships          int
		ok                   bool
	}{
		{"unconfirmed", unconfirmed, false, false, 1, false},
		{"confirmed, open signups", confirmed, false, false, 0, true},
		{"invite-only, in a workspace", confirmed, true, false, 1, true},
		{"invite-only, in none", confirmed, true, false, 0, false},
		{"invite-only operator", confirmed, true, true, 0, true},
		{"unconfirmed operator", unconfirmed, true, true, 3, false},
	} {
		if err := workspaceAllowed(c.u, c.inviteOnly, c.operator, c.memberships); (err == nil) != c.ok {
			t.Errorf("workspaceAllowed %s: %v, want ok %v", c.name, err, c.ok)
		}
	}
}

// TestInviteFits checks that an invitation only works for the address it was sent to.
func TestInviteFits(t *testing.T) {
	inv := pendingInvite{Email: "alice@corp.com", Role: "admin"}
	if err := inviteFits(inv, "alice@corp.com"); err != nil {
		t.Error(err)
	}
	if err := inviteFits(inv, "alice@corp.co"); err == nil || !errors.As(err, new(*apiError)) {
		t.Errorf("an invitation for another address: %v", err)
	}
}

// TestVerifyRoutes checks which confirmation routes need a signed-in user: using a link
// doesn't (it came by email), asking for another does.
func TestVerifyRoutes(t *testing.T) {
	routes := allRoutes()
	for _, p := range []string{"POST /v1/auth/verify", "GET /verify/{token}", "POST /verify/{token}"} {
		if !publicRoutes[p] || !slices.Contains(routes, p) {
			t.Errorf("%s should be a public route", p)
		}
	}
	for _, p := range []string{"POST /v1/me/verify", "GET /verify", "POST /account/verify"} {
		if publicRoutes[p] || !userRoutes[p] || !slices.Contains(routes, p) {
			t.Errorf("%s should need a signed-in user, in no workspace", p)
		}
	}
	if publicRoutes["POST /v1/invitations/accept"] || publicRoutes["POST /invite/{token}"] {
		t.Error("accepting an invitation needs a signed-in user")
	}
}

// TestVerifyPage checks that the confirmation page draws in each of its states, and
// that the link's page confirms only on a click (POST), never on GET.
func TestVerifyPage(t *testing.T) {
	for _, data := range []map[string]any{
		{"Title": "Confirm your email", "Token": "tmv_abc"},
		{"Title": "Confirm your email", "Pending": "alice@corp.com"},
		{"Title": "Email confirmed", "Done": "alice@corp.com"},
	} {
		var b strings.Builder
		if err := verifyPage.ExecuteTemplate(&b, "layout", data); err != nil {
			t.Fatalf("%v: %v", data, err)
		}
		if tok, ok := data["Token"]; ok && !strings.Contains(b.String(), `method="post" action="/verify/`+tok.(string)+`"`) {
			t.Error("the link's page must confirm with a POST form")
		}
	}
	// The dashboard's banner, for a signed-in user who hasn't confirmed yet.
	me := map[string]any{"User": User{Email: "alice@corp.com"}, "Workspace": Workspace{Name: "Acme"}, "Role": "owner"}
	for _, unconfirmed := range []bool{true, false} {
		var b strings.Builder
		data := map[string]any{"Title": "Home", "Done": "x", "Me": me, "Unconfirmed": unconfirmed}
		if err := verifyPage.ExecuteTemplate(&b, "layout", data); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(b.String(), `class="notice busy confirm-email"`); got != unconfirmed {
			t.Errorf("banner shown %v, want %v", got, unconfirmed)
		}
	}
}
