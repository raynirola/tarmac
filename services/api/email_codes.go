// Proving the address before a first second factor. A password (or GitHub) alone must
// not be enough to enroll a second factor, or whoever learns the password of an account
// without one could make it theirs for good. So a pending sign-in whose account has no
// factor yet enrolls only once it proved it has the account's confirmed address in that
// sign-in: with a code emailed there (this file), bound to the sign-in, or by opening a
// confirmation or reset link from it in the same browser or with the same challenge
// (verify.go, password.go). An account whose address isn't confirmed yet confirms it
// first, which proves it.
//
// A code is eight digits, works once, for emailCodeLifetime, and dies after
// emailCodeTries wrong tries; a new one replaces the sign-in's last. Wrong codes count
// against the account like wrong second-factor codes (second_factor_lockout.go). At
// most emailCodesPerHour and emailCodesPerDay go to one mailbox, counted from the
// stored codes under the mailbox's lock.

package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

// Email code settings.
const (
	emailCodeLifetime = 10 * time.Minute
	emailCodeTries    = 5
	emailCodesPerHour = 3  // per mailbox
	emailCodesPerDay  = 10 // per mailbox
)

// Answers about email codes, as people see them.
var (
	errBadEmailCode       = &apiError{http.StatusUnauthorized, "that code isn't right; check the newest email from us"}
	errEmailCodeGone      = &apiError{http.StatusGone, "that code expired or was used up; send a new one"}
	errEmailCodeThrottled = &apiError{http.StatusTooManyRequests, "we sent a few codes already; check your inbox and spam folder, or try again later"}
	errConfirmEmailFirst  = &apiError{http.StatusForbidden, "confirm your email first: open the link we sent you, then come back"}
	errProveEmailFirst    = &apiError{http.StatusForbidden, "enter the code we emailed you first"}
)

// newEmailCode is a code to email: eight random digits, written "1234 5678".
func newEmailCode() string {
	n, err := rand.Int(rand.Reader, big.NewInt(100_000_000))
	if err != nil {
		panic(err)
	}
	c := fmt.Sprintf("%08d", n.Int64())
	return c[:4] + " " + c[4:]
}

// emailCodeHash is the stored hash of a code as someone typed it: without spaces and
// dashes.
func emailCodeHash(code string) string { return hashSecret("emailcode:" + normalizeCode(code)) }

// mayProveEmail says whether pending sign-in p may enroll a first factor yet: it must
// have proved its account's address (errProveEmailFirst), which an unconfirmed address
// can only do by being confirmed (errConfirmEmailFirst).
func mayProveEmail(p pendingSignIn) error {
	switch {
	case p.EmailProved:
		return nil
	case !p.User.EmailVerified:
		return errConfirmEmailFirst
	}
	return errProveEmailFirst
}

// mayEmailCode says whether a mailbox that was sent lastHour codes in the last hour,
// and lastDay in the last day, may get another.
func mayEmailCode(lastHour, lastDay int) bool {
	return lastHour < emailCodesPerHour && lastDay < emailCodesPerDay
}

// sendEmailCode emails a new code for pending sign-in p to its account's confirmed
// address, retiring the sign-in's earlier ones, within the mailbox's limit
// (errEmailCodeThrottled). An unconfirmed address gets none (errConfirmEmailFirst).
func (s *server) sendEmailCode(ctx context.Context, p pendingSignIn) error {
	if !p.User.EmailVerified {
		return errConfirmEmailFirst
	}
	code, mailbox := newEmailCode(), mailboxKey(p.User.Email)
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := lockMailKeys(ctx, tx, "code:"+mailbox); err != nil {
			return err
		}
		var lastHour, lastDay int
		if err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE created_at > now() - interval '1 hour'), count(*)
			FROM email_codes WHERE mailbox = $1 AND created_at > now() - interval '1 day'`, mailbox).Scan(&lastHour, &lastDay); err != nil {
			return err
		}
		if !mayEmailCode(lastHour, lastDay) {
			return errEmailCodeThrottled
		}
		if _, err := tx.Exec(ctx, `UPDATE email_codes SET used_at = now() WHERE pending_hash = $1 AND used_at IS NULL`, p.Hash); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO email_codes (id, pending_hash, user_id, mailbox, code_hash, expires_at) VALUES ($1, $2, $3, $4, $5, $6)`,
			"ec_"+newID(), p.Hash, p.User.ID, mailbox, emailCodeHash(code), time.Now().Add(emailCodeLifetime))
		return err
	})
	if err != nil {
		return err
	}
	subject, body := emailCodeEmail(code)
	s.mail.sendAsync(p.User.Email, subject, body)
	return nil
}

// offerEmailCode emails a code for pending sign-in p if its account has no factor yet
// and still has to prove its address in it: what starting such a sign-in does. A code
// that can't be sent now (a limit) is left for the person to ask for again.
func (s *server) offerEmailCode(ctx context.Context, p pendingSignIn) error {
	if p.EmailProved || !p.User.EmailVerified {
		return nil
	}
	has, err := s.hasFactor(ctx, p.User.ID)
	if err != nil || has {
		return err
	}
	if err := s.sendEmailCode(ctx, p); err != nil && err != errEmailCodeThrottled {
		return err
	}
	return nil
}

// emailCodeOutcome decides a try of a code against the newest live one: whether it
// matched, and whether a wrong one used the code up (its failures, counting this one,
// reached emailCodeTries).
func emailCodeOutcome(storedHash, typed string, failures int) (match, usedUp bool) {
	if subtle.ConstantTimeCompare([]byte(storedHash), []byte(emailCodeHash(typed))) == 1 {
		return true, false
	}
	return false, failures+1 >= emailCodeTries
}

// checkEmailCode tries code as pending sign-in p's emailed code. A right one is used up
// and marks p as having proved its address; a wrong one counts against the code (and
// the caller counts it against the account). It's errBadEmailCode, errEmailCodeGone
// (none live), or errChallengeGone (the sign-in ended).
func (s *server) checkEmailCode(ctx context.Context, p pendingSignIn, code string) error {
	match := false
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var id, hash string
		var failures int
		err := tx.QueryRow(ctx, `SELECT id, code_hash, failures FROM email_codes
			WHERE pending_hash = $1 AND user_id = $2 AND used_at IS NULL AND expires_at > now()
			ORDER BY created_at DESC LIMIT 1 FOR UPDATE`, p.Hash, p.User.ID).Scan(&id, &hash, &failures)
		if errors.Is(err, pgx.ErrNoRows) {
			return errEmailCodeGone
		}
		if err != nil {
			return err
		}
		var usedUp bool
		if match, usedUp = emailCodeOutcome(hash, code, failures); !match {
			// Committed, not rolled back with an error: the wrong try has to count.
			_, err := tx.Exec(ctx, `UPDATE email_codes SET failures = failures + 1,
				used_at = CASE WHEN $2 THEN now() END WHERE id = $1`, id, usedUp)
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE email_codes SET used_at = now() WHERE id = $1`, id); err != nil {
			return err
		}
		return proveEmail(ctx, tx, p.Hash)
	})
	if err == nil && !match {
		return errBadEmailCode
	}
	return err
}

// proveEmail records, in db, that pending sign-in hash proved its account's address,
// or fails with errChallengeGone if it ended.
func proveEmail(ctx context.Context, db querier, hash string) error {
	tag, err := db.Exec(ctx, `UPDATE pending_sign_ins SET email_proved = true WHERE token_hash = $1 AND expires_at > now()`, hash)
	if err == nil && tag.RowsAffected() == 0 {
		return errChallengeGone
	}
	return err
}

// tryEmailCode checks code for pending sign-in p, limited and counted like a
// second-factor code: per account and client first, then a wrong one counts against
// the account (which may lock it for a while, and tells its owner about many).
func (s *server) tryEmailCode(r *http.Request, p pendingSignIn, code string) error {
	if err := s.authLimits.secondFactor(p.User.ID, clientIP(r)); err != nil {
		return err
	}
	if err := s.secondFactorLocked(r.Context(), p.User.ID); err != nil {
		return err
	}
	err := s.checkEmailCode(r.Context(), p, code)
	if err == errBadEmailCode {
		s.failedCode(r, p.User)
	}
	return err
}
