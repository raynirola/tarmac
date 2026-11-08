// The account's own count of wrong second-factor codes, kept in the database so neither
// a restart nor starting a new sign-in resets it (the per-client buckets in
// auth_limits.go are in memory, and each pending sign-in's own allowance is only its
// own). Every wrong code (an authenticator's, a recovery code or an emailed code) from
// any sign-in counts; after freeFailures in a row, each further one refuses codes for a
// while, longer the more there have been (secondFactorLockout), and every
// failureNoticeEvery the owner is emailed. A right code clears the count. Passkeys
// aren't guessable and don't take part.

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
)

// Lockout settings: the wrong codes allowed before any lockout, the first and longest
// lockouts, and how often the owner hears of them.
const (
	freeFailures       = 5
	firstLockout       = time.Minute
	longestLockout     = time.Hour
	failureNoticeEvery = 10
)

// secondFactorLockout is how long codes are refused after the failures-th wrong one in
// a row: nothing for the first freeFailures, then firstLockout, doubling every
// freeFailures more, up to longestLockout.
func secondFactorLockout(failures int) time.Duration {
	if failures < freeFailures {
		return 0
	}
	d := firstLockout
	for n := (failures - freeFailures) / freeFailures; n > 0 && d < longestLockout; n-- {
		d *= 2
	}
	return min(d, longestLockout)
}

// errLockedOut refuses a code while the account is locked, saying for how long.
func errLockedOut(left time.Duration) error {
	minutes := max(1, int(left.Round(time.Minute).Minutes()))
	return &apiError{http.StatusTooManyRequests, fmt.Sprintf("too many wrong codes for this account; try again in %d minute(s)", minutes)}
}

// secondFactorLocked refuses (errLockedOut) a code for user userID while its account is
// locked after wrong ones.
func (s *server) secondFactorLocked(ctx context.Context, userID string) error {
	var left *float64
	err := s.db.QueryRow(ctx, `SELECT EXTRACT(EPOCH FROM second_factor_locked_until - now())::float8
		FROM users WHERE id = $1 AND second_factor_locked_until > now()`, userID).Scan(&left)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && left == nil {
		return nil
	}
	if err != nil {
		return err
	}
	return errLockedOut(time.Duration(*left * float64(time.Second)))
}

// countFailedCode counts a wrong code against user userID's account, locking it for
// secondFactorLockout, and returns how many wrong codes in a row there are now.
func (s *server) countFailedCode(ctx context.Context, userID string) (int, error) {
	var failures int
	err := s.db.QueryRow(ctx, `UPDATE users SET second_factor_failures = second_factor_failures + 1 WHERE id = $1
		RETURNING second_factor_failures`, userID).Scan(&failures)
	if err != nil {
		return 0, err
	}
	if d := secondFactorLockout(failures); d > 0 {
		_, err = s.db.Exec(ctx, `UPDATE users SET second_factor_locked_until = now() + make_interval(secs => $2) WHERE id = $1`, userID, d.Seconds())
	}
	return failures, err
}

// failedCode counts a wrong code from request r against u's account, emailing the
// owner every failureNoticeEvery in a row. (Each sign-in audits its own failures.)
func (s *server) failedCode(r *http.Request, u User) {
	failures, err := s.countFailedCode(r.Context(), u.ID)
	if err != nil {
		return
	}
	if failures%failureNoticeEvery == 0 {
		s.notifyAccount(u, noticeFailedCodes)
	}
}

// clearFailedCodes clears user userID's count of wrong codes, after a right one.
func (s *server) clearFailedCodes(ctx context.Context, userID string) error {
	_, err := s.db.Exec(ctx, `UPDATE users SET second_factor_failures = 0, second_factor_locked_until = NULL
		WHERE id = $1 AND (second_factor_failures > 0 OR second_factor_locked_until IS NOT NULL)`, userID)
	return err
}
