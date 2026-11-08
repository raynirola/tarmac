// Limits on confirmation emails, so signups and resends can't be used to mail arbitrary
// addresses: each mailbox (mailboxKey, every variant of an address together, from any
// account) gets at most verifiesPerHour links an hour and verifiesPerDay a day (counted
// from the stored links), and each client (clientKey) may ask for at most
// verifyMailsPerIP an hour, and its network (networkKey) four times that (counted in
// memory). A signup that would go over is refused before the account exists.
//
// Someone signing up look-alike addresses (a+1@, a.b@...) could use up a mailbox's
// share and keep its owner's account from getting its link. So each account also has
// a share of its own, the same size, which no other account uses up, and the mailbox's
// oldest unconfirmed account may always use its own share, even once the mailbox's is
// gone (verifyCounts.allow). An owner who signed up first is never kept waiting; one
// who signed up after a look-alike gets that account's links, and opening one recovers
// it for them (verify.go). At most twice the mailbox's share goes to it a day.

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

// verifyCounts are the confirmation emails of the last hour and day to a mailbox, and
// to one account of it, and whether that account is the mailbox's oldest unconfirmed
// one. For an address with no account yet, the account's are zero.
type verifyCounts struct {
	MailboxHour, MailboxDay int
	OwnHour, OwnDay         int
	Oldest                  bool
}

// allow says whether another confirmation email may go out after c: within the
// account's own share, and within the mailbox's unless the account is its oldest
// unconfirmed one.
func (c verifyCounts) allow() bool {
	return mayResend(c.OwnHour, c.OwnDay) && (mayResend(c.MailboxHour, c.MailboxDay) || c.Oldest)
}

// mayEmail checks the limits before a confirmation email goes to email, an address
// with no account yet (a sign-up), asked for from ip, and counts it against ip's client
// (clientKey). One refused for the mailbox doesn't count against ip.
func (s *server) mayEmail(ctx context.Context, ip, email string) error {
	return s.mayEmailAccount(ctx, ip, email, "")
}

// mayEmailAccount is mayEmail for email, the address of account userID ("" for none
// yet). The limits are checked again, atomically, when the link is stored
// (recordVerification).
func (s *server) mayEmailAccount(ctx context.Context, ip, email, userID string) error {
	if err := checkVerifyCount(ctx, s.db, email, userID); err != nil {
		return err
	}
	if !s.verifyMails.take(ip) {
		return errVerifyIPThrottled
	}
	return nil
}

// checkVerifyCount refuses another confirmation email to email, the address of
// account userID ("" for none yet), unless verifyCounts.allow, counted through q.
func checkVerifyCount(ctx context.Context, q querier, email, userID string) error {
	var c verifyCounts
	mailbox := mailboxKey(email)
	err := q.QueryRow(ctx, `SELECT count(*) FILTER (WHERE created_at > now() - interval '1 hour'), count(*),
		count(*) FILTER (WHERE user_id = $2 AND created_at > now() - interval '1 hour'), count(*) FILTER (WHERE user_id = $2),
		COALESCE((SELECT id = $2 FROM users WHERE mailbox = $1 AND NOT email_verified ORDER BY created_at, id LIMIT 1), false)
		FROM email_verifications WHERE mailbox = $1 AND created_at > now() - interval '1 day'`, mailbox, userID).
		Scan(&c.MailboxHour, &c.MailboxDay, &c.OwnHour, &c.OwnDay, &c.Oldest)
	if err != nil {
		return err
	}
	if !c.allow() {
		return errVerifyThrottled
	}
	return nil
}

// recordVerification stores a confirmation link with token hash for u's address,
// unless that's over the limits (checkVerifyCount): the count and the insert hold the
// mailbox's lock, so parallel requests can't all get under them.
func (s *server) recordVerification(ctx context.Context, u User, hash string) error {
	mailbox := mailboxKey(u.Email)
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := lockMailKeys(ctx, tx, "verify:"+mailbox); err != nil {
			return err
		}
		if err := checkVerifyCount(ctx, tx, u.Email, u.ID); err != nil {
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
