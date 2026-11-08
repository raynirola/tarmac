// Tests against a real Postgres (see authz_db_test.go) of what else protects accounts:
// passkey ceremonies kept in the database, an operator's reset taking a recent sign-in,
// a pending sign-in never counting as an operator, and confirmation emails to
// look-alike addresses never using up the owner's share.

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
)

// TestCeremoniesDB checks that a ceremony is finished once, only as what it was begun
// for, and that each client may have only so many in progress.
func TestCeremoniesDB(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	c := ceremony{purpose: ceremonyRegister, userID: "usr_1", rpID: "h", data: webauthn.SessionData{Challenge: "c", UserID: []byte("usr_1")}}
	id, err := s.putCeremony(ctx, c, "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.takeCeremony(ctx, id, ceremonyLogin, "usr_1", "h"); err != errCeremonyGone {
		t.Errorf("as another purpose: %v", err)
	}
	if _, err := s.takeCeremony(ctx, id, ceremonyRegister, "usr_1", "h"); err != errCeremonyGone {
		t.Errorf("after a wrong try, which uses it up: %v", err)
	}
	id, _ = s.putCeremony(ctx, c, "192.0.2.1")
	if got, err := s.takeCeremony(ctx, id, ceremonyRegister, "usr_1", "h"); err != nil || got.Challenge != "c" || string(got.UserID) != "usr_1" {
		t.Errorf("take: %+v, %v", got, err)
	}
	for range maxCeremoniesPerClient {
		if _, err := s.putCeremony(ctx, c, "192.0.2.9"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.putCeremony(ctx, c, "192.0.2.9"); err != errCeremoniesFull {
		t.Errorf("over a client's share: %v", err)
	}
	if _, err := s.putCeremony(ctx, c, "198.51.100.1"); err != nil {
		t.Errorf("another client: %v", err)
	}
}

// TestOperatorResetDB checks that an operator's reset takes a recent sign-in, and that
// a pending sign-in of an operator's account isn't an operator's request.
func TestOperatorResetDB(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	op, ann := testUser(t, s, "op@example.com"), testUser(t, s, "ann@example.com")
	s.db.Exec(ctx, `UPDATE users SET operator = true WHERE id = $1`, op.ID)
	c := newTwoFactorClient(t, s)
	_, old, _ := s.newTokenFor(ctx, principal{User: op}, "old", tokenAsk{})
	_, recent, _ := s.newTokenFor(ctx, principal{User: op}, "recent", tokenAsk{SignIn: true})
	body := map[string]string{"email": ann.Email}
	if w := c.do("POST", "/v1/operator/reset-2fa", body, old); w.Code != http.StatusForbidden {
		t.Errorf("a token that isn't a recent sign-in: %d", w.Code)
	}
	if w := c.do("POST", "/v1/operator/reset-2fa", body, recent); w.Code != http.StatusOK {
		t.Errorf("a recent sign-in: %d %s", w.Code, w.Body)
	}

	scope := "http://dash.test"
	token, _ := newSecret("tmp_")
	if err := insertPending(ctx, s.db, op, pendingSignIn{Hash: hashSecret(boundSession(scope, token)), Kind: pendingSession,
		FirstFactor: viaPassword, Next: "/"}, time.Now().Add(pendingLifetime)); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/healthz", nil)
	r.Host = "dash.test"
	r.AddCookie(&http.Cookie{Name: pendingCookie, Value: token})
	if s.operatorRequest(r) {
		t.Error("a pending sign-in counted as an operator")
	}
	r.Header.Set("Authorization", "Bearer "+old)
	if !s.operatorRequest(r) {
		t.Error("an operator's token didn't count")
	}
}

// TestLookalikeConfirmationsDB checks that confirmation emails to look-alike addresses
// can't use up the share of a mailbox's oldest unconfirmed account, while the mailbox
// still gets at most twice its share.
func TestLookalikeConfirmationsDB(t *testing.T) {
	s := testServer(t)
	ctx := context.Background()
	testUser(t, s, "first@example.com")
	owner, _ := s.createUser(ctx, newAccount{Email: "ann@example.com", Name: "Ann"})
	lookalike, _ := s.createUser(ctx, newAccount{Email: "ann+x@example.com", Name: "X"})
	sent := func(u User) int {
		n := 0
		for range verifiesPerDay + 2 {
			if err := s.sendVerification(ctx, u); err == nil {
				n++
			} else if err != errVerifyThrottled {
				t.Fatal(err)
			}
		}
		return n
	}
	if n := sent(lookalike); n != verifiesPerHour {
		t.Errorf("the look-alike got %d, want the mailbox's %d an hour", n, verifiesPerHour)
	}
	if n := sent(owner); n != verifiesPerHour {
		t.Errorf("the owner got %d once the mailbox's share was used, want their own %d", n, verifiesPerHour)
	}
	if err := s.mayEmail(ctx, "192.0.2.1", "Ann+y@example.com"); err != errVerifyThrottled {
		t.Errorf("a sign-up once the mailbox's share was used: %v", err)
	}
}
