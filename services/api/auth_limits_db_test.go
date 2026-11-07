// Tests against a real Postgres that the account routes anyone can call check their
// limit or their link before hashing anything. They run only with TEST_DATABASE_URL set
// to a database they may migrate (a scratch one, never the platform's own).

package main

import (
	"context"
	"errors"
	"testing"
)

// TestLinksCheckedBeforeHashing checks that a reset or confirmation link that doesn't
// exist, and a sign-in over its limit, are refused without hashing anything.
func TestLinksCheckedBeforeHashing(t *testing.T) {
	s := &server{db: testDB(t), authLimits: testAuthLimits(1)}
	ctx := context.Background()
	before := hashesRun.Load()
	if _, _, err := s.resetPassword(ctx, "no-such-token", "a long new password"); !isStatus(err, 404) {
		t.Errorf("an unknown reset link: %v", err)
	}
	if _, _, err := s.confirmEmail(ctx, "no-such-token", confirmation{NewPassword: "a long new password"}); err == nil {
		t.Error("an unknown confirmation link should be refused")
	}
	for range 3 {
		s.authLimits.login("nobody@example.com", "203.0.113.9")
	}
	if _, err := s.authenticateUser(ctx, "nobody@example.com", "a password", "203.0.113.9"); err != errTooManyAttempts {
		t.Errorf("a sign-in over its limit: %v", err)
	}
	if hashesRun.Load() != before {
		t.Errorf("%d passwords were hashed for refused requests", hashesRun.Load()-before)
	}
}

// isStatus reports whether err is an API error with status code.
func isStatus(err error, code int) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.status == code
}
