// Tests for email verification and the account checks around it: confirmation links,
// the order signup checks things in, and what an unconfirmed account may do.

package main

import (
	"context"
	"errors"
	"fmt"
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

// TestMayResend checks the hourly and daily limits on confirmation emails to an address.
func TestMayResend(t *testing.T) {
	for hour := 0; hour <= verifiesPerHour+1; hour++ {
		for day := hour; day <= verifiesPerDay+1; day++ {
			if got, want := mayResend(hour, day), hour < verifiesPerHour && day < verifiesPerDay; got != want {
				t.Errorf("mayResend(%d, %d) = %v, want %v", hour, day, got, want)
			}
		}
	}
	if mayResend(0, verifiesPerDay) {
		t.Error("resends are capped per day, even spread out over it")
	}
}

// TestWindowLimiter checks the per-IP limit on confirmation emails: at most limit an
// hour per key, refused hits not counted, and keys forgotten once their hits age out.
func TestWindowLimiter(t *testing.T) {
	now := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	l := newWindowLimiter(3, time.Hour)
	l.now = func() time.Time { return now }
	for i := range 3 {
		if !l.take("1.2.3.4") {
			t.Fatalf("hit %d refused, want allowed", i+1)
		}
	}
	if l.take("1.2.3.4") {
		t.Error("a fourth hit within the hour was allowed")
	}
	if !l.take("5.6.7.8") {
		t.Error("another IP is limited separately")
	}
	now = now.Add(59 * time.Minute)
	if l.take("1.2.3.4") {
		t.Error("still within the hour, still refused")
	}
	now = now.Add(time.Minute)
	if !l.take("1.2.3.4") {
		t.Error("an hour after the first hits, it's allowed again (refused hits don't count)")
	}
	now = now.Add(2 * time.Hour)
	l.take("9.9.9.9")
	if _, ok := l.hits["client 5.6.7.8"]; ok || len(l.hits) != 2 {
		t.Errorf("keys with only old hits should be forgotten; have %v", l.hits)
	}
}

// TestWindowLimiterNetworks checks that the mail limits count a client's network too:
// four clients' worth from one IPv6 /48 (or IPv4 /24), however many /56s it spreads
// over, and a hit the network refuses isn't counted against its client.
func TestWindowLimiterNetworks(t *testing.T) {
	l := newWindowLimiter(2, time.Hour)
	for i := range 4 {
		for range 2 {
			if !l.take(fmt.Sprintf("2001:db8:7:%x00::1", i)) {
				t.Fatalf("client %d refused within its share", i)
			}
		}
	}
	if l.take("2001:db8:7:ff00::1") {
		t.Error("a fifth client of the same /48 should be refused")
	}
	if !l.take("2001:db8:8::1") || !l.take("198.51.100.1") {
		t.Error("other networks are counted apart")
	}
	if got := len(l.recent("client "+clientKey("2001:db8:7:ff00::1"), time.Now())); got != 0 {
		t.Errorf("the refused client has %d hits counted, want 0", got)
	}
}

// TestConfirmRule checks who may use a confirmation link, and how: someone signed in as
// its account just confirms; anyone else must set a new password, which recovers the
// account from whoever made it.
func TestConfirmRule(t *testing.T) {
	const pw = "long enough password"
	for _, c := range []struct {
		name    string
		account string
		c       confirmation
		recover bool
		status  int // 0: allowed
	}{
		{"signed in as the account", "usr_1", confirmation{SignedInAs: "usr_1"}, false, 0},
		{"signed in as it, password ignored", "usr_1", confirmation{SignedInAs: "usr_1", NewPassword: "x"}, false, 0},
		{"not signed in, no password", "usr_1", confirmation{}, true, http.StatusForbidden},
		{"not signed in, short password", "usr_1", confirmation{NewPassword: "short"}, true, http.StatusBadRequest},
		{"not signed in, new password", "usr_1", confirmation{NewPassword: pw}, true, 0},
		{"signed in as someone else", "usr_1", confirmation{SignedInAs: "usr_2"}, true, http.StatusForbidden},
		{"someone else, new password", "usr_1", confirmation{SignedInAs: "usr_2", NewPassword: pw}, true, 0},
		{"no account matches no one", "", confirmation{}, true, http.StatusForbidden},
	} {
		recover, err := confirmRule(c.account, c.c)
		if recover != c.recover {
			t.Errorf("%s: recover %v, want %v", c.name, recover, c.recover)
		}
		if got := errStatus(err); (err == nil) != (c.status == 0) || (err != nil && got != c.status) {
			t.Errorf("%s: err %v, want status %d", c.name, err, c.status)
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
	limited string                   // an email (or IP) that had too many confirmation emails
	calls   []string
	created newAccount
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

func (f *fakeSignup) mayEmail(_ context.Context, ip, email string) error {
	f.calls = append(f.calls, "mayEmail")
	if f.limited != "" && (email == f.limited || ip == f.limited) {
		return errVerifyThrottled
	}
	return nil
}

func (f *fakeSignup) createUser(_ context.Context, a newAccount) (User, error) {
	f.calls = append(f.calls, "createUser")
	if a.Email == f.taken {
		return User{}, errExists
	}
	f.created = a
	return User{ID: "usr_1", Email: a.Email, Name: a.Name, EmailVerified: a.Verified}, nil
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
// bypass, and too many confirmation emails), that new accounts start unconfirmed except
// the first, and that only uninvited signups may make workspaces of their own.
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
		creates    bool // may create workspaces of its own
	}{
		{"bad password", true, false, signupRequest{Email: "alice@corp.com", Password: "short"}, 400, nil, false, false},
		{"bad email", true, false, signupRequest{Email: "nope", Password: pw}, 400, nil, false, false},
		{"invite-only without an invitation", true, true, signupRequest{Email: "eve@evil.com", Password: pw}, 403,
			[]string{"anyUsers"}, false, false},
		{"invite-only with a bogus invitation", true, true, signupRequest{Email: "eve@evil.com", Password: pw, Invite: "x"}, 404,
			[]string{"anyUsers", "pendingInvitation"}, false, false},
		{"open signups with a bogus invitation", true, false, signupRequest{Email: "eve@evil.com", Password: pw, Invite: "x"}, 404,
			[]string{"anyUsers", "pendingInvitation"}, false, false},
		{"someone else's invitation", true, true, signupRequest{Email: "eve@evil.com", Password: pw, Invite: "tmi_good"}, 403,
			[]string{"anyUsers", "pendingInvitation"}, false, false},
		{"too many emails to the address", true, false, signupRequest{Email: "spam@corp.com", Password: pw}, 429,
			[]string{"anyUsers", "mayEmail"}, false, false},
		{"too many emails from the IP", true, false, signupRequest{Email: "carol@corp.com", Password: pw, ClientIP: "spam@corp.com"}, 429,
			[]string{"anyUsers", "mayEmail"}, false, false},
		{"email taken", true, false, signupRequest{Email: "bob@corp.com", Password: pw}, 409,
			[]string{"anyUsers", "mayEmail", "createUser"}, false, false},
		{"invited: joins nothing until it accepts", true, true, signupRequest{Email: "Alice@Corp.com", Password: pw, Invite: "tmi_good"}, 0,
			[]string{"anyUsers", "pendingInvitation", "mayEmail", "createUser", "sendVerification"}, false, false},
		{"invited, open signups: still no workspaces of its own", true, false, signupRequest{Email: "alice@corp.com", Password: pw, Invite: "tmi_good"}, 0,
			[]string{"anyUsers", "pendingInvitation", "mayEmail", "createUser", "sendVerification"}, false, false},
		{"open signup: own workspace, unconfirmed", true, false, signupRequest{Email: "carol@corp.com", Password: pw}, 0,
			[]string{"anyUsers", "mayEmail", "createUser", "createWorkspace", "sendVerification"}, false, true},
		{"first account, even invite-only", false, true, signupRequest{Email: "owner@corp.com", Password: pw}, 0,
			[]string{"anyUsers", "createUser", "createWorkspace"}, true, true},
	} {
		f := &fakeSignup{users: c.users, invites: invites, taken: "bob@corp.com", limited: "spam@corp.com"}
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
		if c.status == 0 && f.created.CreatesWorkspaces != c.creates {
			t.Errorf("%s: may create workspaces %v, want %v", c.name, f.created.CreatesWorkspaces, c.creates)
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
		name                          string
		u                             User
		inviteOnly, operator, creates bool
		ok                            bool
	}{
		{"unconfirmed", unconfirmed, false, false, true, false},
		{"confirmed, open signups", confirmed, false, false, false, true},
		{"invite-only, allowed (first account, or by the operator)", confirmed, true, false, true, true},
		{"invite-only, only invited", confirmed, true, false, false, false},
		{"invite-only operator", confirmed, true, true, false, true},
		{"unconfirmed operator", unconfirmed, true, true, true, false},
	} {
		if err := workspaceAllowed(c.u, c.inviteOnly, c.operator, c.creates); (err == nil) != c.ok {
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

// TestVerifyPage checks that the confirmation page draws in each of its states, that
// the link's page confirms only on a click (POST), never on GET, that someone not
// signed in as the link's account must choose a new password, and that confirming
// doesn't claim to join workspaces.
func TestVerifyPage(t *testing.T) {
	signIn := "/login?next=%2Fverify%2Ftmv_abc"
	for _, data := range []map[string]any{
		{"Title": "Confirm your email", "Token": "tmv_abc", "Email": "alice@corp.com", "Mine": true, "SignIn": signIn},
		{"Title": "Confirm your email", "Token": "tmv_abc", "Email": "alice@corp.com", "SignIn": signIn},
		{"Title": "Confirm your email", "Token": "tmv_abc", "Email": "alice@corp.com", "SignIn": signIn, "Err": "passwords are at least 10 characters"},
		{"Title": "Confirm your email", "Pending": "alice@corp.com"},
		{"Title": "Email confirmed", "Done": "alice@corp.com"},
		{"Title": "Email confirmed", "Done": "alice@corp.com", "Recovered": true},
	} {
		var b strings.Builder
		if err := verifyPage.ExecuteTemplate(&b, "layout", data); err != nil {
			t.Fatalf("%v: %v", data, err)
		}
		html := b.String()
		if tok, ok := data["Token"]; ok && !strings.Contains(html, `method="post" action="/verify/`+tok.(string)+`"`) {
			t.Error("the link's page must confirm with a POST form")
		}
		_, linkPage := data["Token"]
		asksPassword := strings.Contains(html, `name="password"`)
		if want := linkPage && data["Mine"] != true; asksPassword != want {
			t.Errorf("%v: asks for a new password %v, want %v", data, asksPassword, want)
		}
		if linkPage && data["Mine"] != true && !strings.Contains(html, `href="`+signIn+`"`) {
			t.Errorf("%v: no way to sign in instead", data)
		}
		if strings.Contains(html, "joined") {
			t.Errorf("%v: confirming joins nothing", data)
		}
		if err, ok := data["Err"]; ok && !strings.Contains(html, err.(string)) {
			t.Errorf("%v: the error isn't shown", data)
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

// TestNewWorkspacePage checks that someone who may not create workspaces is told why,
// with no form to try.
func TestNewWorkspacePage(t *testing.T) {
	for _, blocked := range []string{"", "only administrators create workspaces here"} {
		var b strings.Builder
		data := map[string]any{"Title": "New workspace"}
		if blocked != "" {
			data["Blocked"] = blocked
		}
		if err := newWorkspacePage.ExecuteTemplate(&b, "layout", data); err != nil {
			t.Fatal(err)
		}
		hasForm := strings.Contains(b.String(), `action="/workspaces/new"`)
		if hasForm != (blocked == "") || !strings.Contains(b.String(), blocked) {
			t.Errorf("blocked %q: form shown %v", blocked, hasForm)
		}
	}
}
