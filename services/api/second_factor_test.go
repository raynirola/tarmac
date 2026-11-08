// Tests of two-factor authentication without a database: TOTP against RFC 6238's test
// vectors, its drift window and replay protection, recovery codes, the pending sign-in's
// gate (which routes it reaches), challenge and approval expiry, the second-factor
// limits, the recent sign-in window, and what can be removed.

package main

import (
	"html/template"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

// rfcSecret is RFC 6238's SHA-1 test key.
var rfcSecret = []byte("12345678901234567890")

// TestTOTPVectors checks codes against RFC 6238's SHA-1 vectors (Appendix B), as six
// digits: the last six of its eight.
func TestTOTPVectors(t *testing.T) {
	for _, c := range []struct {
		unix int64
		want string
	}{
		{59, "287082"}, {1111111109, "081804"}, {1111111111, "050471"},
		{1234567890, "005924"}, {2000000000, "279037"}, {20000000000, "353130"},
	} {
		if got := totpCode(rfcSecret, totpStep(time.Unix(c.unix, 0))); got != c.want {
			t.Errorf("at %d: %s, want %s", c.unix, got, c.want)
		}
	}
}

// TestTOTPMatch checks the drift window (a step either side), that a code works once
// per device (its step must be later than the last used), and what isn't a code.
func TestTOTPMatch(t *testing.T) {
	now := time.Unix(1111111111, 0)
	step := totpStep(now)
	for name, c := range map[string]struct {
		code     string
		lastStep int64
		want     bool
	}{
		"now":                {totpCode(rfcSecret, step), 0, true},
		"a step ago":         {totpCode(rfcSecret, step-1), 0, true},
		"a step ahead":       {totpCode(rfcSecret, step+1), 0, true},
		"two steps ago":      {totpCode(rfcSecret, step-2), 0, false},
		"two steps ahead":    {totpCode(rfcSecret, step+2), 0, false},
		"used already":       {totpCode(rfcSecret, step), step, false},
		"older than used":    {totpCode(rfcSecret, step-1), step, false},
		"spaces and dashes":  {"050 471", 0, true},
		"wrong":              {"000000", 0, false},
		"too short":          {"05047", 0, false},
		"letters":            {"abcdef", 0, false},
		"a later step after": {totpCode(rfcSecret, step+1), step, true},
	} {
		got, ok := totpMatch(rfcSecret, c.code, now, c.lastStep)
		if ok != c.want {
			t.Errorf("%s: %v, want %v", name, ok, c.want)
		}
		if ok && got <= c.lastStep {
			t.Errorf("%s: matched step %d, not after %d", name, got, c.lastStep)
		}
	}
}

// TestTOTPSetup checks secrets, the otpauth URI apps read (issuer tarmac, labelled with
// the email) and its QR code, and telling codes from recovery codes.
func TestTOTPSetup(t *testing.T) {
	s := newTOTPSecret()
	if len(s) != 20 || string(s) == string(newTOTPSecret()) {
		t.Errorf("secret %x", s)
	}
	uri := totpURI(rfcSecret, "ann@example.com")
	for _, want := range []string{"otpauth://totp/tarmac:ann@example.com?", "secret=GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ", "issuer=tarmac",
		"algorithm=SHA1", "digits=6", "period=30"} {
		if !strings.Contains(uri, want) {
			t.Errorf("URI %s lacks %s", uri, want)
		}
	}
	svg := string(qrSVG(uri))
	if !strings.HasPrefix(svg, `<svg class="qr"`) || !strings.Contains(svg, "M") || strings.Contains(svg, "ann@") {
		t.Errorf("QR code %.80s...", svg)
	}
	if !isTOTPCode("123 456") || isTOTPCode("abcd-efgh-jkmn-pqrs") || isTOTPCode("12345") {
		t.Error("isTOTPCode")
	}
}

// TestRecoveryCodes checks a set: ten distinct codes of 16 symbols in groups of four,
// hashed the same however they're typed back.
func TestRecoveryCodes(t *testing.T) {
	codes := newRecoveryCodes()
	if len(codes) != recoveryCodeCount || recoveryCodeCount != 10 {
		t.Fatalf("%d codes", len(codes))
	}
	format := regexp.MustCompile(`^[0-9a-hjkmnp-tv-z]{4}(-[0-9a-hjkmnp-tv-z]{4}){3}$`)
	seen := map[string]bool{}
	for _, c := range codes {
		if !format.MatchString(c) || seen[c] {
			t.Errorf("code %q (seen: %v)", c, seen[c])
		}
		seen[c] = true
	}
	h := recoveryCodeHash("ab01-cd23-ef45-gh67")
	for _, typed := range []string{"AB01CD23EF45GH67", " ab01 cd23 ef45 gh67 ", "abo1-cd23-ef45-gh67", "abOl-cd23-ef45-gh67", "abOi-cd23-ef45-gh67"} {
		if recoveryCodeHash(typed) != h {
			t.Errorf("%q hashes differently", typed)
		}
	}
	if recoveryCodeHash("ab01-cd23-ef45-gh68") == h || strings.Contains(h, "ab01") {
		t.Error("another code hashes the same, or the hash shows the code")
	}
}

// TestPendingGate checks which routes a sign-in waiting for its second factor reaches:
// on the dashboard only pendingRoutes (anything else goes to the second-factor page),
// and no API route at all; and that a full session is sent away from the pages only a
// pending sign-in uses.
func TestPendingGate(t *testing.T) {
	s := &server{}
	pending := func(*http.Request) (credential, error) {
		return credential{User: User{ID: "usr_1"}, Via: "dashboard", Pending: true, PendingHash: "h"}, nil
	}
	full := func(*http.Request) (credential, error) {
		return credential{User: User{ID: "usr_1"}, Via: "dashboard", Session: "s", Scope: scopeFull}, nil
	}
	reached := 0
	for _, pattern := range allRoutes() {
		if publicRoutes[pattern] {
			continue
		}
		method, path, _ := strings.Cut(pattern, " ")
		ran := false
		var seen principal
		h := s.protectWith(pattern, pending, func(w http.ResponseWriter, r *http.Request) { ran, seen = true, mustPrincipal(r) })
		w := httptest.NewRecorder()
		h(w, httptest.NewRequest(method, path, nil))
		api := strings.HasPrefix(path, "/v1/")
		switch {
		case pendingRoutes[pattern]:
			reached++
			if !ran || !seen.Pending || seen.Workspace.ID != "" {
				t.Errorf("a pending sign-in can't reach %s (status %d)", pattern, w.Code)
			}
		case api:
			if ran || w.Code != http.StatusUnauthorized {
				t.Errorf("a pending sign-in on %s: status %d, handler ran: %v", pattern, w.Code, ran)
			}
		default:
			if ran || w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login/2fa" {
				t.Errorf("a pending sign-in on %s: status %d to %q, handler ran: %v", pattern, w.Code, w.Header().Get("Location"), ran)
			}
		}
	}
	if reached != len(pendingRoutes) {
		t.Errorf("reached %d of the %d pending routes; is each registered?", reached, len(pendingRoutes))
	}
	for pattern := range pendingRoutes {
		method, path, _ := strings.Cut(pattern, " ")
		ran := false
		w := httptest.NewRecorder()
		s.protectWith(pattern, full, func(http.ResponseWriter, *http.Request) { ran = true })(w, httptest.NewRequest(method, path, nil))
		if want := pattern == "POST /logout"; ran != want {
			t.Errorf("a full session on %s: handler ran %v, want %v", pattern, ran, want)
		}
	}
}

// mustPrincipal is the principal protect gave a request.
func mustPrincipal(r *http.Request) principal {
	p, _ := principalFrom(r.Context())
	return p
}

// TestPendingSignInsExpire checks that pending sign-ins are only found, and only used
// up, while unexpired, and that their answers say to sign in again.
func TestPendingSignInsExpire(t *testing.T) {
	if !strings.Contains(pendingSQL, "p.expires_at > now()") || !strings.Contains(pendingSQL, "p.kind = $2") {
		t.Errorf("an expired pending sign-in, or one of another kind, still counts:\n%s", pendingSQL)
	}
	if pendingLifetime != 10*time.Minute || maxSecondFactorFailures != 10 {
		t.Error("pending sign-ins last 10 minutes and allow 10 wrong codes")
	}
	if errStatus(errChallengeGone) != http.StatusGone || errStatus(errTooManyCodes) != http.StatusTooManyRequests || errStatus(errBadCode) != http.StatusUnauthorized {
		t.Error("only a wrong code is a 401, which clients answer by asking again")
	}
	for n, want := range map[int]bool{1: true, 2: false, 4: false, 5: true, 9: false, 10: true} {
		if auditFailureNow(n) != want {
			t.Errorf("failure %d audited: %v", n, !want)
		}
	}
}

// TestCLIApprovals checks the browser approval flow: a code approves once, the CLI's
// poll gets the account once, polls too close together wait, and requests expire.
func TestCLIApprovals(t *testing.T) {
	var a cliApprovals
	now := time.Now()
	handle, code, err := a.start(now)
	if err != nil || !regexp.MustCompile(`^[BCDFGHJKLMNPQRSTVWXZ]{4}-[BCDFGHJKLMNPQRSTVWXZ]{4}$`).MatchString(code) {
		t.Fatalf("start: %q, %v", code, err)
	}
	if u, err := a.poll(handle, now); u != nil || err != nil {
		t.Errorf("before approval: %v, %v", u, err)
	}
	if err := a.approve("WRNG-CODE", User{ID: "usr_1"}, now); err != errApprovalCode {
		t.Errorf("a wrong code: %v", err)
	}
	if err := a.approve(strings.ToLower(strings.ReplaceAll(code, "-", " ")), User{ID: "usr_1"}, now); err != nil {
		t.Errorf("approving as typed: %v", err)
	}
	if err := a.approve(code, User{ID: "usr_2"}, now); err != errApprovalCode {
		t.Errorf("approved twice: %v", err)
	}
	if u, _ := a.poll(handle, now.Add(time.Second)); u != nil {
		t.Error("a poll too soon after the last got the token")
	}
	if u, err := a.poll(handle, now.Add(cliPollInterval+time.Second)); err != nil || u == nil || u.ID != "usr_1" {
		t.Errorf("after approval: %v, %v", u, err)
	}
	if _, err := a.poll(handle, now.Add(2*cliPollInterval+time.Second)); err != errApprovalGone {
		t.Errorf("polled again after the token: %v", err)
	}
	handle, code, _ = a.start(now)
	late := now.Add(cliApprovalLifetime + time.Second)
	if err := a.approve(code, User{ID: "usr_1"}, late); err != errApprovalCode {
		t.Errorf("approving an expired request: %v", err)
	}
	if _, err := a.poll(handle, late); err != errApprovalGone {
		t.Errorf("polling an expired request: %v", err)
	}
}

// TestSecondFactorLimits checks that second-factor attempts are limited per account and
// client, and per account from everywhere, apart from password attempts; loopback only
// by the account's ceiling.
func TestSecondFactorLimits(t *testing.T) {
	l := testAuthLimits(1) // bursts of 3
	for i := range 3 {
		if err := l.secondFactor("usr_1", "192.0.2.1"); err != nil {
			t.Fatalf("attempt %d: %v", i+1, err)
		}
	}
	if err := l.secondFactor("usr_1", "192.0.2.1"); err != errTooManyAttempts {
		t.Errorf("a fourth attempt at once: %v", err)
	}
	if err := l.secondFactor("usr_1", "192.0.2.2"); err != errTooManyAttempts {
		t.Errorf("the account's ceiling holds from another address: %v", err)
	}
	if err := l.secondFactor("usr_2", "192.0.2.1"); err != nil {
		t.Errorf("another account: %v", err)
	}
	if err := l.login("ann@example.com", "192.0.2.1"); err != nil {
		t.Errorf("passwords are counted apart: %v", err)
	}
	for range 3 {
		l.secondFactor("usr_3", "127.0.0.1")
	}
	if err := l.secondFactor("usr_3", "127.0.0.1"); err != errTooManyAttempts {
		t.Errorf("loopback past the ceiling: %v", err)
	}
	var none *authLimits
	if none.secondFactor("usr_1", "192.0.2.1") != nil {
		t.Error("no limits allow everything")
	}
}

// TestNeedRecent checks the recent sign-in window: both factors proved within 10
// minutes; a credential that never proved them (a token made by a token, or by a
// browser approval) never counts.
func TestNeedRecent(t *testing.T) {
	now := time.Now()
	for name, c := range map[string]struct {
		at   time.Time
		want error
	}{
		"just now":          {now, nil},
		"9 minutes ago":     {now.Add(-9 * time.Minute), nil},
		"11 minutes ago":    {now.Add(-11 * time.Minute), errNeedRecentSignIn},
		"never":             {time.Time{}, errNeedRecentSignIn},
		"far in the future": {now.Add(time.Hour), errNeedRecentSignIn},
	} {
		if err := needRecent(principal{VerifiedAt: c.at}, now); err != c.want {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	g, _ := grantToken(principal{}, tokenAsk{SignIn: true}, now, time.Hour, 2*time.Hour)
	if g.VerifiedAt == nil || !g.VerifiedAt.Equal(now) {
		t.Error("a sign-in's token counts as a recent sign-in")
	}
	g, _ = grantToken(principal{TokenID: "tok_1", Scope: scopeFull, Expires: now.Add(time.Hour)}, tokenAsk{SignIn: true}, now, time.Hour, 2*time.Hour)
	if g.VerifiedAt != nil {
		t.Error("a token made by a token isn't a sign-in")
	}
	if g, _ := grantToken(principal{}, tokenAsk{}, now, time.Hour, 2*time.Hour); g.VerifiedAt != nil {
		t.Error("a token not made by signing in isn't a recent sign-in")
	}
}

// TestFactorRules checks that the last factor can't be removed, and the methods a
// pending API sign-in offers.
func TestFactorRules(t *testing.T) {
	one := factors{TOTP: []totpDevice{{ID: "otp_1"}}, RecoveryLeft: 10}
	if mayRemove(one) != errLastFactor || mayRemove(factors{Passkeys: []passkeyInfo{{}}}) != errLastFactor {
		t.Error("the last factor can be removed")
	}
	if mayRemove(factors{TOTP: []totpDevice{{}}, Passkeys: []passkeyInfo{{}}}) != nil {
		t.Error("one of two factors can't be removed")
	}
	if got := strings.Join(one.methods(), ","); got != "totp,recovery" {
		t.Errorf("methods %s", got)
	}
	if got := strings.Join(factors{Passkeys: []passkeyInfo{{}}}.methods(), ","); got != "passkey" {
		t.Errorf("passkey-only methods %s", got)
	}
}

// TestTwoFactorPagesRender draws each two-factor page in its states, so a template that
// fails when executed (not just parsed) is caught here.
func TestTwoFactorPagesRender(t *testing.T) {
	now := time.Now()
	setup := totpSetupData("otp_1", rfcSecret, "ann@example.com")
	me := map[string]any{"User": User{Email: "ann@example.com", Name: "Ann", EmailVerified: true}, "Workspace": Workspace{Name: "Ann's"},
		"Role": "owner", "Workspaces": []Workspace{}}
	f := factors{TOTP: []totpDevice{{ID: "otp_1", Name: "Phone", CreatedAt: now, LastUsedAt: &now}},
		Passkeys: []passkeyInfo{{ID: "pk_1", Name: "Laptop", RPID: "tarmac.localhost", CreatedAt: now}}, RecoveryLeft: 7}
	for _, c := range []struct {
		name string
		page *template.Template
		data map[string]any
		want string
	}{
		{"sign-in", loginPage, map[string]any{"Title": "Sign in", "Next": "/", "Passkeys": true}, "Sign in with a passkey"},
		{"second factor", secondFactorPage, map[string]any{"Email": "ann@example.com", "TOTP": true, "Passkeys": true, "Next": "/"}, "Use a passkey"},
		{"enroll", enrollPage, map[string]any{"Email": "ann@example.com", "PasskeysHere": true}, "Use an authenticator app"},
		{"enroll setup", enrollPage, map[string]any{"Setup": setup, "Err": "nope"}, "GEZDGNBVGY3TQOJQ"},
		{"enroll codes", enrollPage, map[string]any{"Finish": true, "Codes": []string{"aaaa-bbbb-cccc-dddd"}}, "aaaa-bbbb-cccc-dddd"},
		{"enroll codes shown", enrollPage, map[string]any{"Finish": true}, "shown already"},
		{"confirm", confirmPage, map[string]any{"Email": "ann@example.com", "HasPassword": true, "PasskeysHere": true, "Next": "/account"}, "Confirm it"},
		{"CLI approval", cliApprovePage, map[string]any{"Email": "ann@example.com", "Code": "BCDF-GHJK"}, "BCDF-GHJK"},
		{"CLI approved", cliApprovePage, map[string]any{"Approved": true}, "Approved"},
		{"keep GitHub", confirmGitHubPage, map[string]any{"Login": "ann"}, "Keep signing in with GitHub as ann"},
		{"account", accountPage, map[string]any{"Me": me, "Factors": f, "PasskeysHere": true, "Recent": true, "TOTPSetup": setup,
			"NewCodes": []string{"aaaa-bbbb-cccc-dddd"}}, "7 of 10 left"},
	} {
		w := httptest.NewRecorder()
		render(w, c.page, c.data)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("%s: status %d, lacks %q:\n%.300s", c.name, w.Code, c.want, w.Body.String())
		}
	}
}
