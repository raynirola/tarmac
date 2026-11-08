// Tests of two-factor sign-in against a real Postgres, through the router, skipped
// without one (see authz_db_test.go): enrolling an authenticator app through the API
// after the emailed code, codes used once, recovery codes, the dashboard's pending
// sign-in, the last factor, and an operator's reset.

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

// twoFactorClient drives the router as a client would, keeping the cookies it's set.
type twoFactorClient struct {
	t       *testing.T
	mux     http.Handler
	cookies map[string]string
}

// newTwoFactorClient is a client of s's full route table.
func newTwoFactorClient(t *testing.T, s *server) *twoFactorClient {
	rt := &router{mux: http.NewServeMux(), s: s}
	s.registerRoutes(rt)
	return &twoFactorClient{t: t, mux: rt.mux, cookies: map[string]string{}}
}

// do sends a request (JSON for /v1/ paths, a form otherwise) with the bearer token, if
// any, and the cookies so far, and keeps the cookies it sets.
func (c *twoFactorClient) do(method, path string, body map[string]string, token string) *httptest.ResponseRecorder {
	var r *http.Request
	if strings.HasPrefix(path, "/v1/") {
		b, _ := json.Marshal(body)
		r = httptest.NewRequest(method, path, strings.NewReader(string(b)))
	} else {
		form := url.Values{}
		for k, v := range body {
			form.Set(k, v)
		}
		r = httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	r.Host = "dash.test"
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range c.cookies {
		r.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	w := httptest.NewRecorder()
	c.mux.ServeHTTP(w, r)
	for _, ck := range w.Result().Cookies() {
		if ck.MaxAge < 0 {
			delete(c.cookies, ck.Name)
		} else {
			c.cookies[ck.Name] = ck.Value
		}
	}
	return w
}

// json is a response's JSON body.
func (c *twoFactorClient) json(w *httptest.ResponseRecorder) map[string]any {
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		c.t.Fatalf("not JSON (%d): %s", w.Code, w.Body)
	}
	return m
}

// TestTwoFactorSignInDB checks signing in through the API and the dashboard with a
// second factor, from enrolling the first one to an operator removing them all.
func TestTwoFactorSignInDB(t *testing.T) {
	s := testServer(t)
	s.logins = &loginLimiter{fails: map[string][]time.Time{}}
	mail := catchMail(s)
	ctx := context.Background()
	const pw = "correct horse battery"
	ann, err := s.createUser(ctx, newAccount{Email: "ann@example.com", Name: "Ann", Password: pw, Verified: true})
	if err != nil {
		t.Fatal(err)
	}
	c := newTwoFactorClient(t, s)
	creds := map[string]string{"email": ann.Email, "password": pw}

	// No factor yet: the password gets a challenge to enroll with, not a token, and a
	// code goes to the address; enrolling takes it.
	w := c.do("POST", "/v1/auth/login", creds, "")
	step := c.json(w)
	if w.Code != http.StatusForbidden || step["enrollment_required"] != true || step["email_code_sent"] != true || step["token"] != nil {
		t.Fatalf("login without a factor: %d %v", w.Code, step)
	}
	challenge := step["challenge"].(string)
	if w := c.do("POST", "/v1/auth/login/enroll", map[string]string{"challenge": challenge}, ""); w.Code != http.StatusForbidden {
		t.Fatalf("enrolled on the password alone: %d %s", w.Code, w.Body)
	}
	if w := c.do("POST", "/v1/auth/login/enroll/email", map[string]string{"challenge": challenge, "code": "0000 0000"}, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("a wrong emailed code: %d", w.Code)
	}
	emailed := mail.last(t, ann.Email, emailCodePattern)
	if w := c.do("POST", "/v1/auth/login/enroll/email", map[string]string{"challenge": challenge, "code": emailed}, ""); w.Code != http.StatusOK {
		t.Fatalf("the emailed code: %d %s", w.Code, w.Body)
	}
	setup := c.json(c.do("POST", "/v1/auth/login/enroll", map[string]string{"challenge": challenge}, ""))
	secret, err := totpEncoding.DecodeString(setup["secret"].(string))
	if err != nil {
		t.Fatal(err)
	}
	confirm := map[string]string{"challenge": challenge, "device": setup["device"].(string), "code": "000000"}
	if w := c.do("POST", "/v1/auth/login/enroll/confirm", confirm, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("a wrong code confirmed the app: %d", w.Code)
	}
	now := time.Now()
	confirm["code"] = totpCode(secret, totpStep(now))
	done := c.json(c.do("POST", "/v1/auth/login/enroll/confirm", confirm, ""))
	token, _ := done["token"].(string)
	codes, _ := done["recovery_codes"].([]any)
	if token == "" || len(codes) != 10 {
		t.Fatalf("enrolling: %v", done)
	}
	if !mail.got(ann.Email, "Two-factor authentication is on for your tarmac account") {
		t.Errorf("the owner wasn't told: %v", mail.subjects(ann.Email))
	}
	if w := c.do("GET", "/v1/me", nil, token); w.Code != http.StatusOK {
		t.Errorf("the new token: %d", w.Code)
	}
	if w := c.do("POST", "/v1/tokens", map[string]string{"name": "ci"}, token); w.Code != http.StatusCreated {
		t.Errorf("a token just signed in makes tokens: %d %s", w.Code, w.Body)
	}

	// With a factor: a challenge, then a code, each code once.
	w = c.do("POST", "/v1/auth/login", creds, "")
	step = c.json(w)
	if w.Code != http.StatusOK || step["challenge"] == nil || step["enrollment_required"] != nil {
		t.Fatalf("login: %d %v", w.Code, step)
	}
	finish := map[string]string{"challenge": step["challenge"].(string), "code": totpCode(secret, totpStep(now))}
	if w := c.do("POST", "/v1/auth/login/second-factor", finish, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("a code used to enroll worked again: %d", w.Code)
	}
	finish["code"] = totpCode(secret, totpStep(now)+1)
	if done := c.json(c.do("POST", "/v1/auth/login/second-factor", finish, "")); done["token"] == nil {
		t.Errorf("the next code: %v", done)
	}
	if w := c.do("POST", "/v1/auth/login/second-factor", finish, ""); w.Code != http.StatusGone {
		t.Errorf("a challenge used twice: %d", w.Code)
	}

	// A recovery code works once.
	step = c.json(c.do("POST", "/v1/auth/login", creds, ""))
	finish = map[string]string{"challenge": step["challenge"].(string), "code": strings.ToUpper(codes[0].(string))}
	if done := c.json(c.do("POST", "/v1/auth/login/second-factor", finish, "")); done["token"] == nil {
		t.Errorf("a recovery code: %v", done)
	}
	if !mail.got(ann.Email, "A recovery code was used on your tarmac account") {
		t.Errorf("the owner wasn't told of the recovery code: %v", mail.subjects(ann.Email))
	}
	step = c.json(c.do("POST", "/v1/auth/login", creds, ""))
	finish["challenge"] = step["challenge"].(string)
	if w := c.do("POST", "/v1/auth/login/second-factor", finish, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("a recovery code used twice: %d", w.Code)
	}

	// The dashboard: the password starts a pending sign-in that reaches only the
	// second-factor page, and a code turns it into a session.
	w = c.do("POST", "/login", map[string]string{"email": ann.Email, "password": pw, "next": "/account"}, "")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login/2fa" || c.cookies[pendingCookie] == "" || c.cookies[sessionCookie] != "" {
		t.Fatalf("dashboard login: %d to %q, cookies %v", w.Code, w.Header().Get("Location"), c.cookies)
	}
	if w := c.do("GET", "/account", nil, ""); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login/2fa" {
		t.Errorf("a pending sign-in on the account page: %d to %q", w.Code, w.Header().Get("Location"))
	}
	if w := c.do("GET", "/v1/me", nil, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("a pending sign-in on the API: %d", w.Code)
	}
	if w := c.do("GET", "/login/2fa", nil, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "authenticator app") {
		t.Errorf("the second-factor page: %d", w.Code)
	}
	w = c.do("POST", "/login/2fa", map[string]string{"code": codes[1].(string)}, "")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/account" || c.cookies[sessionCookie] == "" || c.cookies[pendingCookie] != "" {
		t.Fatalf("finishing: %d to %q, cookies %v", w.Code, w.Header().Get("Location"), c.cookies)
	}
	if w := c.do("GET", "/login/2fa", nil, ""); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Errorf("a full session on the second-factor page: %d to %q", w.Code, w.Header().Get("Location"))
	}

	// The last factor stays; an operator can remove them all, signing the account out.
	if err := s.removeFactor(ctx, ann, "totp", setup["device"].(string), ""); err != errLastFactor {
		t.Errorf("removing the last factor: %v", err)
	}
	if _, err := s.resetSecondFactor(ctx, "ANN@example.com"); err != nil {
		t.Fatal(err)
	}
	if !mail.got(ann.Email, "Your tarmac two-factor authentication was reset") {
		t.Errorf("the owner wasn't told of the reset: %v", mail.subjects(ann.Email))
	}
	if f, _ := s.factorsOf(ctx, ann.ID); f.count() != 0 || f.RecoveryLeft != 0 {
		t.Errorf("after the reset: %+v", f)
	}
	if w := c.do("GET", "/v1/me", nil, token); w.Code != http.StatusUnauthorized {
		t.Errorf("a token after the reset: %d", w.Code)
	}
	w = c.do("POST", "/v1/auth/login", creds, "")
	if step := c.json(w); w.Code != http.StatusForbidden || step["enrollment_required"] != true || step["email_code_sent"] != true {
		t.Errorf("signing in after the reset enrolls again, after an emailed code: %d %v", w.Code, step)
	}
}

// TestUserKeysDB checks that account secrets are sealed with the account's own data
// key, which opens them only for that account.
func TestUserKeysDB(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	ann, bob := testUser(t, s, "ann@example.com"), testUser(t, s, "bob@example.com")
	sealed, err := s.keys.sealUser(ctx, ann.ID, kindTOTP, []byte("secret"))
	if err != nil || !strings.HasPrefix(sealed, sealedPrefix) {
		t.Fatalf("sealed %q, %v", sealed, err)
	}
	if got, err := s.keys.openUser(ctx, ann.ID, kindTOTP, sealed); err != nil || string(got) != "secret" {
		t.Errorf("open: %q, %v", got, err)
	}
	if _, err := s.keys.openUser(ctx, bob.ID, kindTOTP, sealed); err == nil {
		t.Error("another account opened it")
	}
	if _, err := s.keys.openUser(ctx, ann.ID, kindTOTP, "secret"); err == nil {
		t.Error("plaintext was taken as sealed")
	}
	var n int
	s.db.QueryRow(ctx, `SELECT count(*) FROM user_keys`).Scan(&n)
	if n != 2 {
		t.Errorf("%d account keys, want 2", n)
	}
	if err := s.keys.rewrap(ctx); err != nil {
		t.Errorf("rewrapping: %v", err)
	}
}

// TestPasskeyStorageDB checks a passkey stored and read back signs in (its account found
// by the passkey, on its host only), its counter is kept, and with an authenticator app
// beside it either can be removed.
func TestPasskeyStorageDB(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	ann := testUser(t, s, "ann@example.com")
	rp := testRP(t)
	k := newSoftKey(t, "tarmac.localhost", []byte(ann.ID))
	cred, err := registerSoftKey(t, rp, passkeyUser{user: ann}, k, "http://tarmac.localhost:8080", flagUP|flagUV)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.savePasskey(ctx, ann, "tarmac.localhost", " Laptop ", cred, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.savePasskey(ctx, ann, "tarmac.localhost", "again", cred, nil); statusOf(err) != http.StatusConflict {
		t.Errorf("the same passkey twice: %v", err)
	}
	signIn := func(rpID string) (passkeyUser, error) {
		assertion, data, err := beginPasskeyLogin(rp)
		if err != nil {
			t.Fatal(err)
		}
		pu, got, err := finishPasskeyLogin(rp, *data, k.assert(t, assertion.Response.Challenge.String(), "http://tarmac.localhost:8080", flagUP|flagUV),
			s.passkeyLookup(ctx, rpID))
		if err == nil {
			err = s.recordPasskeyUse(ctx, got)
		}
		return pu, err
	}
	if pu, err := signIn("tarmac.localhost"); err != nil || pu.user.ID != ann.ID {
		t.Fatalf("signing in: %v, %v", pu.user, err)
	}
	if _, err := signIn("tarmac.local"); err != errPasskeyFailed {
		t.Errorf("a passkey for another host: %v", err)
	}
	if _, err := signIn("tarmac.localhost"); err != nil {
		t.Errorf("signing in again: %v", err)
	}
	var count int64
	s.db.QueryRow(ctx, `SELECT sign_count FROM passkeys WHERE user_id = $1`, ann.ID).Scan(&count)
	if count != int64(k.counter) {
		t.Errorf("stored counter %d, want %d", count, k.counter)
	}
	f, _ := s.factorsOf(ctx, ann.ID)
	if len(f.Passkeys) != 1 || f.Passkeys[0].Name != "Laptop" || f.Passkeys[0].LastUsedAt == nil {
		t.Fatalf("factors %+v", f)
	}
	id, secret, err := s.startTOTP(ctx, ann, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.confirmTOTP(ctx, ann, id, totpCode(secret, totpStep(time.Now())), nil); err != nil {
		t.Fatal(err)
	}
	if err := s.removeFactor(ctx, ann, "passkey", f.Passkeys[0].ID, ""); err != nil {
		t.Errorf("removing one of two factors: %v", err)
	}
	if err := s.removeFactor(ctx, ann, "totp", id, ""); err != errLastFactor {
		t.Errorf("then the last: %v", err)
	}
}

// TestDashboardEnrollDB checks a new account's way in on the dashboard: signing up (as
// the install's first account, confirmed from the start) leads to enrollment, which
// first takes the code emailed to the address; the authenticator app's setup shows its
// QR code and key, a code confirms it and shows the recovery codes, and only then does
// the browser get a session.
func TestDashboardEnrollDB(t *testing.T) {
	s := testServer(t)
	mail := catchMail(s)
	c := newTwoFactorClient(t, s)
	w := c.do("POST", "/signup", map[string]string{"email": "ann@example.com", "password": "correct horse battery"}, "")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login/enroll" || c.cookies[sessionCookie] != "" {
		t.Fatalf("signup: %d to %q", w.Code, w.Header().Get("Location"))
	}
	if w := c.do("GET", "/login/2fa", nil, ""); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login/enroll" {
		t.Errorf("the second-factor page without a factor: %d to %q", w.Code, w.Header().Get("Location"))
	}
	if w := c.do("POST", "/login/finish", nil, ""); w.Code == http.StatusSeeOther {
		t.Error("finished signing in without enrolling")
	}
	if w := c.do("GET", "/login/enroll", nil, ""); !strings.Contains(w.Body.String(), "We emailed a code to ann@example.com") {
		t.Fatalf("enrollment doesn't ask for the emailed code: %d", w.Code)
	}
	if w := c.do("POST", "/login/enroll/totp", nil, ""); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login/enroll" {
		t.Fatalf("set up an app before the emailed code: %d to %q", w.Code, w.Header().Get("Location"))
	}
	if w := c.do("POST", "/login/enroll/passkey/options", nil, ""); w.Code != http.StatusForbidden {
		t.Errorf("began a passkey before the emailed code: %d", w.Code)
	}
	if w := c.do("POST", "/login/enroll/email", map[string]string{"code": "0000 0000"}, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("a wrong emailed code: %d", w.Code)
	}
	w = c.do("POST", "/login/enroll/email", map[string]string{"code": mail.last(t, "ann@example.com", emailCodePattern)}, "")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login/enroll" {
		t.Fatalf("the emailed code: %d to %q", w.Code, w.Header().Get("Location"))
	}
	w = c.do("POST", "/login/enroll/totp", nil, "")
	body := w.Body.String()
	device := regexp.MustCompile(`name="device" value="(otp_[^"]+)"`).FindStringSubmatch(body)
	key := regexp.MustCompile(`class="secret-key">([A-Z2-7]+)<`).FindStringSubmatch(body)
	if w.Code != http.StatusOK || device == nil || key == nil || !strings.Contains(body, "<svg class=\"qr\"") {
		t.Fatalf("setup: %d\n%s", w.Code, body)
	}
	secret, _ := totpEncoding.DecodeString(key[1])
	w = c.do("POST", "/login/enroll/totp/confirm", map[string]string{"device": device[1], "code": totpCode(secret, totpStep(time.Now()))}, "")
	if w.Code != http.StatusOK || strings.Count(w.Body.String(), "<li><code>") != 10 || c.cookies[sessionCookie] != "" {
		t.Fatalf("confirming: %d, session %q", w.Code, c.cookies[sessionCookie])
	}
	w = c.do("POST", "/login/finish", nil, "")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" || c.cookies[sessionCookie] == "" || c.cookies[pendingCookie] != "" {
		t.Errorf("finishing: %d to %q, cookies %v", w.Code, w.Header().Get("Location"), c.cookies)
	}
	if w := c.do("GET", "/account", nil, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "10 of 10 left") {
		t.Errorf("the account page: %d", w.Code)
	}
}
