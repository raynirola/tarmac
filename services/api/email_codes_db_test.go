// Tests against a real Postgres (see authz_db_test.go) of proving the address before a
// first second factor: the emailed code's rules, an unconfirmed account confirming
// first (through the API with its challenge, and in the browser of its pending
// sign-in), the account's persistent count of wrong codes, the checks made in the
// transaction that adds a factor, and what the reaper removes.

package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// pendingFor starts a pending API sign-in for u and returns it.
func pendingFor(t *testing.T, s *server, u User) pendingSignIn {
	t.Helper()
	p, _, _, err := s.newChallenge(context.Background(), u, viaPassword)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestEmailCodeRulesDB checks that an emailed code proves the address of the sign-in it
// was sent for only, once; dies after its wrong tries; is replaced by a newer one; and
// that a mailbox gets only so many.
func TestEmailCodeRulesDB(t *testing.T) {
	s := testServer(t)
	mail := catchMail(s)
	ctx := context.Background()
	ann := testUser(t, s, "ann@example.com")
	p, other := pendingFor(t, s, ann), pendingFor(t, s, ann)
	if err := s.sendEmailCode(ctx, p); err != nil {
		t.Fatal(err)
	}
	code := mail.last(t, ann.Email, emailCodePattern)
	if err := s.checkEmailCode(ctx, other, code); err != errEmailCodeGone {
		t.Errorf("a code for another sign-in: %v", err)
	}
	if err := s.checkEmailCode(ctx, p, strings.ReplaceAll(code, " ", "-")); err != nil {
		t.Fatalf("the code, as typed: %v", err)
	}
	if err := s.checkEmailCode(ctx, p, code); err != errEmailCodeGone {
		t.Errorf("a code used twice: %v", err)
	}
	if got, _ := s.pendingByHash(ctx, p.Hash, pendingAPI); !got.EmailProved {
		t.Error("the sign-in didn't prove the address")
	}

	if err := s.sendEmailCode(ctx, other); err != nil {
		t.Fatal(err)
	}
	old := mail.last(t, ann.Email, emailCodePattern)
	if err := s.sendEmailCode(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := s.checkEmailCode(ctx, other, old); err != errBadEmailCode {
		t.Errorf("a replaced code: %v", err)
	}
	for i := range emailCodeTries - 1 {
		if err := s.checkEmailCode(ctx, other, "0000 0000"); err != errBadEmailCode {
			t.Fatalf("wrong try %d: %v", i+2, err)
		}
	}
	if err := s.checkEmailCode(ctx, other, mail.last(t, ann.Email, emailCodePattern)); err != errEmailCodeGone {
		t.Errorf("a code after its wrong tries: %v", err)
	}
	if err := s.sendEmailCode(ctx, other); err != errEmailCodeThrottled {
		t.Errorf("a fourth code within the hour: %v", err)
	}
	unconfirmed, _ := s.createUser(ctx, newAccount{Email: "bob@example.com", Name: "Bob"})
	if err := s.sendEmailCode(ctx, pendingFor(t, s, unconfirmed)); err != errConfirmEmailFirst {
		t.Errorf("a code to an unconfirmed address: %v", err)
	}
}

// TestConfirmThenEnrollDB checks that an account whose address isn't confirmed can't
// enroll, and that confirming it with the link, along with its sign-in (the API's
// challenge, or the browser's pending sign-in), proves the address for enrolling.
func TestConfirmThenEnrollDB(t *testing.T) {
	s := testServer(t)
	mail := catchMail(s)
	testUser(t, s, "first@example.com") // so sign-ups after it aren't confirmed from the start
	c := newTwoFactorClient(t, s)

	w := c.do("POST", "/v1/auth/signup", map[string]string{"email": "bob@example.com", "password": "correct horse battery"}, "")
	step := c.json(w)
	if w.Code != http.StatusCreated || step["email_unconfirmed"] != true || step["email_code_sent"] != nil {
		t.Fatalf("signup: %d %v", w.Code, step)
	}
	challenge := step["challenge"].(string)
	if w := c.do("POST", "/v1/auth/login/enroll", map[string]string{"challenge": challenge}, ""); w.Code != http.StatusForbidden ||
		!strings.Contains(w.Body.String(), "confirm your email first") {
		t.Fatalf("enrolled unconfirmed: %d %s", w.Code, w.Body)
	}
	if w := c.do("POST", "/v1/auth/login/enroll/email/send", map[string]string{"challenge": challenge}, ""); w.Code != http.StatusAccepted || len(mail.to("bob@example.com")) != 2 {
		t.Errorf("another confirmation link: %d, %d mails", w.Code, len(mail.to("bob@example.com")))
	}
	link := mail.last(t, "bob@example.com", verifyLinkPattern)
	if w := c.do("POST", "/v1/auth/verify", map[string]string{"token": link, "challenge": challenge}, ""); w.Code != http.StatusOK {
		t.Fatalf("confirming with the challenge: %d %s", w.Code, w.Body)
	}
	if setup := c.json(c.do("POST", "/v1/auth/login/enroll", map[string]string{"challenge": challenge}, "")); setup["secret"] == nil {
		t.Errorf("enrolling once confirmed: %v", setup)
	}

	// In the browser: the link opened where the account's sign-in is pending.
	w = c.do("POST", "/signup", map[string]string{"email": "carol@example.com", "password": "correct horse battery"}, "")
	if w.Header().Get("Location") != "/login/enroll" {
		t.Fatalf("signup: %d to %q", w.Code, w.Header().Get("Location"))
	}
	if w := c.do("GET", "/login/enroll", nil, ""); !strings.Contains(w.Body.String(), "Confirm your email first") {
		t.Fatalf("enrollment before confirming: %d", w.Code)
	}
	link = mail.last(t, "carol@example.com", verifyLinkPattern)
	w = c.do("POST", "/verify/"+link, nil, "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `href="/login/enroll"`) {
		t.Fatalf("confirming in the pending browser: %d\n%s", w.Code, w.Body)
	}
	if w := c.do("GET", "/login/enroll", nil, ""); !strings.Contains(w.Body.String(), "Use an authenticator app") {
		t.Errorf("enrollment once confirmed: %d", w.Code)
	}

	// Another account's pending sign-in doesn't count: it takes a new password.
	d := newTwoFactorClient(t, s)
	d.do("POST", "/signup", map[string]string{"email": "dan@example.com", "password": "correct horse battery"}, "")
	c.do("POST", "/signup", map[string]string{"email": "eve@example.com", "password": "correct horse battery"}, "")
	if w := c.do("POST", "/verify/"+mail.last(t, "dan@example.com", verifyLinkPattern), nil, ""); w.Code != http.StatusForbidden {
		t.Errorf("another account's sign-in confirmed it: %d", w.Code)
	}
}

// TestSecondFactorLockoutDB checks that wrong codes count against the account across
// sign-ins, lock it for a while, tell the owner after many, and that a right code
// clears the count.
func TestSecondFactorLockoutDB(t *testing.T) {
	s := testServer(t)
	mail := catchMail(s)
	ctx := context.Background()
	ann := testUser(t, s, "ann@example.com")
	id, secret, _ := s.startTOTP(ctx, ann, "")
	if _, err := s.confirmTOTP(ctx, ann, id, totpCode(secret, totpStep(time.Now())), nil); err != nil {
		t.Fatal(err)
	}
	c := newTwoFactorClient(t, s)
	try := func(code string) int {
		_, challenge, _, err := s.newChallenge(ctx, ann, viaPassword)
		if err != nil {
			t.Fatal(err)
		}
		return c.do("POST", "/v1/auth/login/second-factor", map[string]string{"challenge": challenge, "code": code}, "").Code
	}
	for i := range freeFailures {
		if got := try("000000"); got != http.StatusUnauthorized {
			t.Fatalf("wrong code %d, each in a new sign-in: %d", i+1, got)
		}
	}
	right := totpCode(secret, totpStep(time.Now())+1)
	if got := try(right); got != http.StatusTooManyRequests {
		t.Errorf("a right code while locked: %d", got)
	}
	unlock := func() { s.db.Exec(ctx, `UPDATE users SET second_factor_locked_until = NULL WHERE id = $1`, ann.ID) }
	for range failureNoticeEvery - freeFailures {
		unlock()
		try("000000")
	}
	if !mail.got(ann.Email, "Wrong two-factor codes on your tarmac account") {
		t.Errorf("no notice after %d wrong codes: %v", failureNoticeEvery, mail.subjects(ann.Email))
	}
	unlock()
	if got := try(right); got != http.StatusOK {
		t.Fatalf("the right code once unlocked: %d", got)
	}
	var failures int
	s.db.QueryRow(ctx, `SELECT second_factor_failures FROM users WHERE id = $1`, ann.ID).Scan(&failures)
	if failures != 0 {
		t.Errorf("%d failures left after a right code", failures)
	}
}

// TestAddFactorChecksDB checks what adding a factor checks in its transaction: the
// account's credentials epoch, and for a first factor that its sign-in is still there,
// proved the address, and that the account still has none.
func TestAddFactorChecksDB(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	ann := testUser(t, s, "ann@example.com")
	confirm := func(u User, p *pendingSignIn) error {
		id, secret, err := s.startTOTP(ctx, u, "")
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.confirmTOTP(ctx, u, id, totpCode(secret, totpStep(time.Now())), p)
		return err
	}
	p := pendingFor(t, s, ann)
	if err := confirm(ann, &p); err != errProveEmailFirst {
		t.Errorf("a sign-in that didn't prove the address: %v", err)
	}
	if err := proveEmail(ctx, s.db, p.Hash); err != nil {
		t.Fatal(err)
	}
	stale := ann
	stale.Epoch--
	if err := confirm(stale, &p); err != errCredentialsChanged {
		t.Errorf("an account signed out everywhere meanwhile: %v", err)
	}
	s.db.Exec(ctx, `DELETE FROM pending_sign_ins WHERE token_hash = $1`, p.Hash)
	if err := confirm(ann, &p); err != errChallengeGone {
		t.Errorf("a sign-in that ended: %v", err)
	}
	p = pendingFor(t, s, ann)
	proveEmail(ctx, s.db, p.Hash)
	if err := confirm(ann, &p); err != nil {
		t.Fatalf("the first factor: %v", err)
	}
	q := pendingFor(t, s, ann)
	proveEmail(ctx, s.db, q.Hash)
	if err := confirm(ann, &q); err != errAlreadyEnabled {
		t.Errorf("a second first factor: %v", err)
	}
	if err := confirm(ann, nil); err != nil {
		t.Errorf("another factor from the account page: %v", err)
	}
}

// TestReapSignInsDB checks that the reaper removes expired pending sign-ins, day-old
// emailed codes and unconfirmed authenticator apps, and expired approvals and
// ceremonies, and keeps the rest.
func TestReapSignInsDB(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	ann := testUser(t, s, "ann@example.com")
	live := pendingFor(t, s, ann)
	old := pendingFor(t, s, ann)
	for _, q := range []string{
		`UPDATE pending_sign_ins SET expires_at = now() - interval '1 minute' WHERE token_hash = '` + old.Hash + `'`,
		`INSERT INTO email_codes (id, pending_hash, user_id, mailbox, code_hash, expires_at, created_at)
			VALUES ('ec_old', 'x', '` + ann.ID + `', 'm', 'h', now(), now() - interval '2 days'),
			('ec_new', 'x', '` + ann.ID + `', 'm', 'h', now(), now())`,
		`INSERT INTO totp_devices (id, user_id, name, secret, created_at) VALUES ('otp_old', '` + ann.ID + `', 'a', 's', now() - interval '2 days')`,
		`INSERT INTO cli_approvals (handle_hash, code, client, network, ip, expires_at) VALUES ('h', 'BCDF-GHJK', 'c', 'n', 'i', now() - interval '1 second')`,
		`INSERT INTO passkey_ceremonies (id_hash, purpose, rp_id, data, client, expires_at) VALUES ('h', 'login', 'r', '{}', 'c', now() - interval '1 second')`,
	} {
		if _, err := s.db.Exec(ctx, q); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	if err := reapSignIns(ctx, s.db); err != nil {
		t.Fatal(err)
	}
	var left int
	s.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM pending_sign_ins) + (SELECT count(*) FROM email_codes) + (SELECT count(*) FROM totp_devices)
		+ (SELECT count(*) FROM cli_approvals) + (SELECT count(*) FROM passkey_ceremonies)`).Scan(&left)
	if _, err := s.pendingByHash(ctx, live.Hash, pendingAPI); err != nil || left != 2 {
		t.Errorf("%d rows left (want the live sign-in and the new code), live: %v", left, err)
	}
}
