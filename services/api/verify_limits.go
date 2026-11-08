// Limits on confirmation emails, so signups and resends can't be used to mail arbitrary
// addresses: each mailbox (mailboxKey, every variant of an address together, from any
// account) gets at most verifiesPerHour links an hour and verifiesPerDay a day (counted
// from the stored links), and each client (clientKey) may ask for at most
// verifyMailsPerIP an hour, and its network (networkKey) four times that (counted in
// memory). A signup that would go over is refused before the account exists.

package main

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// The limits on confirmation emails.
const (
	verifiesPerHour  = 3  // per mailbox
	verifiesPerDay   = 6  // per mailbox: the cap on resends
	verifyMailsPerIP = 20 // per client an hour, signups and resends together
)

// errVerifyThrottled refuses another confirmation email to an address that had a few.
var errVerifyThrottled = &apiError{http.StatusTooManyRequests, "we sent a few confirmation emails already; check your inbox and spam folder, or try again later"}

// errVerifyIPThrottled refuses another confirmation email asked for from a client that
// asked for many.
var errVerifyIPThrottled = &apiError{http.StatusTooManyRequests, "too many confirmation emails were asked for from your network; try again in an hour"}

// mayResend says whether an address that was sent lastHour confirmation links in the
// last hour, and lastDay in the last day, may get another.
func mayResend(lastHour, lastDay int) bool {
	return lastHour < verifiesPerHour && lastDay < verifiesPerDay
}

// mayEmail checks the limits before a confirmation email goes to email, asked for from
// ip, and counts it against ip's client (clientKey). One refused for the mailbox doesn't
// count against ip. The mailbox's limit is checked again, atomically, when the link is
// stored (recordVerification).
func (s *server) mayEmail(ctx context.Context, ip, email string) error {
	if err := checkVerifyCount(ctx, s.db, email); err != nil {
		return err
	}
	if !s.verifyMails.take(ip) {
		return errVerifyIPThrottled
	}
	return nil
}

// checkVerifyCount refuses another confirmation email to email's mailbox if it had its
// share in the last hour or day, counted through q.
func checkVerifyCount(ctx context.Context, q querier, email string) error {
	var lastHour, lastDay int
	if err := q.QueryRow(ctx, `SELECT count(*) FILTER (WHERE created_at > now() - interval '1 hour'), count(*)
		FROM email_verifications WHERE mailbox = $1 AND created_at > now() - interval '1 day'`, mailboxKey(email)).Scan(&lastHour, &lastDay); err != nil {
		return err
	}
	if !mayResend(lastHour, lastDay) {
		return errVerifyThrottled
	}
	return nil
}

// recordVerification stores a confirmation link with token hash for u's address,
// unless its mailbox had its share of them: the count and the insert hold the
// mailbox's lock, so parallel requests can't all get under the limit.
func (s *server) recordVerification(ctx context.Context, u User, hash string) error {
	mailbox := mailboxKey(u.Email)
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := lockMailKeys(ctx, tx, "verify:"+mailbox); err != nil {
			return err
		}
		if err := checkVerifyCount(ctx, tx, u.Email); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO email_verifications (token_hash, user_id, email, expires_at, mailbox) VALUES ($1, $2, $3, $4, $5)`,
			hash, u.ID, u.Email, time.Now().Add(verifyLifetime), mailbox)
		return err
	})
}

// windowLimiter allows each key at most limit hits in any window. It forgets keys whose
// hits are all older than the window, so many keys don't add up.
type windowLimiter struct {
	limit  int
	window time.Duration
	now    func() time.Time // time.Now, but for tests

	mu        sync.Mutex
	hits      map[string][]time.Time
	lastSweep time.Time
}

// newWindowLimiter makes a windowLimiter of limit hits per window.
func newWindowLimiter(limit int, window time.Duration) *windowLimiter {
	return &windowLimiter{limit: limit, window: window, now: time.Now, hits: map[string][]time.Time{}}
}

// take counts a hit from the client at ip and reports whether it's within the limits:
// limit for its client (clientKey) and networkClients times that for its network
// (networkKey). A refused hit isn't counted against either.
func (l *windowLimiter) take(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if now.Sub(l.lastSweep) >= l.window {
		l.sweep(now)
	}
	keys := []struct {
		key   string
		limit int
	}{{"client " + clientKey(ip), l.limit}, {"net " + networkKey(ip), networkClients * l.limit}}
	ok := true
	for _, k := range keys {
		l.hits[k.key] = l.recent(k.key, now)
		ok = ok && len(l.hits[k.key]) < k.limit
	}
	if !ok {
		return false
	}
	for _, k := range keys {
		l.hits[k.key] = append(l.hits[k.key], now)
	}
	return true
}

// recent is key's hits within the window before now.
func (l *windowLimiter) recent(key string, now time.Time) []time.Time {
	var recent []time.Time
	for _, t := range l.hits[key] {
		if now.Sub(t) < l.window {
			recent = append(recent, t)
		}
	}
	return recent
}

// sweep forgets keys with no hits within the window before now.
func (l *windowLimiter) sweep(now time.Time) {
	for key := range l.hits {
		if len(l.recent(key, now)) == 0 {
			delete(l.hits, key)
		}
	}
	l.lastSweep = now
}
