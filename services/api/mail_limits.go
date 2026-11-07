// Limits on the email the platform sends to addresses its users type in, so it can't be
// used to mail strangers in bulk: per recipient, per client network (an IPv6 client's
// /64, counted in memory), and for invitations per inviter and per workspace too.
// Invitations are counted per mailbox (mailboxKey), not per address, since
// a+1@gmail.com and a.b@gmail.com reach the same inbox as a@gmail.com and ab@gmail.com.
// Counts come from the rows each email leaves (confirmation links, reset links,
// invitations), read and written in one transaction that holds an advisory lock on
// every key it counts by, so parallel requests can't all slip under a limit. Limits on
// confirmation emails are in verify_limits.go.

package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The limits on reset and invitation emails that an operator can't change.
const (
	otherMailsPerIP  = 30 // reset and invitation emails asked for from one client network an hour
	resetsPerDay     = 6  // per account; resetsPerHour is in password.go
	invitesToPerHour = 3  // invitation emails to one address, from anyone
	invitesToPerDay  = 5
)

// errMailIPThrottled refuses another email asked for from a client network that asked
// for many.
var errMailIPThrottled = &apiError{http.StatusTooManyRequests, "too many emails were asked for from your network; try again in an hour"}

// ipKey is what a client's emails are counted by: its IPv4 address, or its IPv6
// address's /64, which one client usually holds all of.
func ipKey(ip string) string {
	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.To4() != nil {
		return ip
	}
	return parsed.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// lockMailKeys takes, until tx ends, an advisory lock on each key, in a fixed order so
// two transactions can't deadlock. Whoever counts and records email by a key holds its
// lock while doing both.
func lockMailKeys(ctx context.Context, tx querier, keys ...string) error {
	keys = slices.Clone(keys)
	slices.Sort(keys)
	for _, k := range slices.Compact(keys) {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "mail:"+k); err != nil {
			return err
		}
	}
	return nil
}

// --- invitations

// mailboxKey is the inbox an address reaches, for counting the email sent to it: in
// lowercase, without a +tag, and for Gmail without the dots it ignores. It's the same
// as mailboxSQL, part for part.
func mailboxKey(email string) string {
	parts := strings.Split(strings.ToLower(email), "@")
	local, domain := strings.Split(parts[0], "+")[0], ""
	if len(parts) > 1 {
		domain = parts[1]
	}
	if domain == "gmail.com" || domain == "googlemail.com" {
		local, domain = strings.ReplaceAll(local, ".", ""), "gmail.com"
	}
	return local + "@" + domain
}

// mailboxSQL is mailboxKey of the email column, in SQL.
const mailboxSQL = `(CASE WHEN split_part(lower(email), '@', 2) IN ('gmail.com', 'googlemail.com')
	THEN replace(split_part(split_part(lower(email), '@', 1), '+', 1), '.', '') || '@gmail.com'
	ELSE split_part(split_part(lower(email), '@', 1), '+', 1) || '@' || split_part(lower(email), '@', 2) END)`

// inviteLimits are how many invitations one inviter, and one workspace, may send an
// hour and a day.
type inviteLimits struct {
	PerHour, PerDay int
}

// loadInviteLimits reads INVITATIONS_PER_HOUR (default 20) and INVITATIONS_PER_DAY
// (default 100) through getenv.
func loadInviteLimits(getenv func(string) string) (inviteLimits, error) {
	l := inviteLimits{PerHour: 20, PerDay: 100}
	for key, n := range map[string]*int{"INVITATIONS_PER_HOUR": &l.PerHour, "INVITATIONS_PER_DAY": &l.PerDay} {
		if v := getenv(key); v != "" {
			i, err := strconv.Atoi(v)
			if err != nil || i <= 0 {
				return l, fmt.Errorf("%s=%q isn't a positive number", key, v)
			}
			*n = i
		}
	}
	return l, nil
}

// inviteCounts are the invitations made in the last hour and day by an inviter, in a
// workspace, and to a mailbox.
type inviteCounts struct {
	ByHour, ByDay int
	InHour, InDay int
	ToHour, ToDay int
}

// allow decides whether an invitation may be made after c, and whether it may be
// emailed. One over the inviter's or workspace's limit is refused; one to an address
// that got several is made but not emailed, so the inviter passes the link on another
// way and nobody can fill a stranger's inbox.
func (l inviteLimits) allow(c inviteCounts) (email bool, err error) {
	if c.ByHour >= l.PerHour || c.ByDay >= l.PerDay || c.InHour >= l.PerHour || c.InDay >= l.PerDay {
		return false, &apiError{http.StatusTooManyRequests, "that's a lot of invitations at once; try again later"}
	}
	return c.ToHour < invitesToPerHour && c.ToDay < invitesToPerDay, nil
}

// countInvites counts in tx the invitations of the last day by userID, in wsID and to
// mailbox (mailboxKey). Revoked invitations count: they're kept, expired.
func countInvites(ctx context.Context, tx querier, userID, wsID, mailbox string) (c inviteCounts, err error) {
	err = tx.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE invited_by = $1 AND created_at > now() - interval '1 hour'), count(*) FILTER (WHERE invited_by = $1),
		count(*) FILTER (WHERE workspace_id = $2 AND created_at > now() - interval '1 hour'), count(*) FILTER (WHERE workspace_id = $2),
		count(*) FILTER (WHERE to_mailbox AND created_at > now() - interval '1 hour'), count(*) FILTER (WHERE to_mailbox)
		FROM (SELECT *, `+mailboxSQL+` = $3 AS to_mailbox FROM invitations WHERE created_at > now() - interval '1 day') i
		WHERE invited_by = $1 OR workspace_id = $2 OR to_mailbox`,
		userID, wsID, mailbox).Scan(&c.ByHour, &c.ByDay, &c.InHour, &c.InDay, &c.ToHour, &c.ToDay)
	return c, err
}

// recordInvite stores inv, from userID in wsID with token hash, within the limits on
// invitations, asked for from ip. It reports whether inv may be emailed.
func (s *server) recordInvite(ctx context.Context, ip, userID, wsID, hash string, inv Invitation) (email bool, err error) {
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		mailbox := mailboxKey(inv.Email)
		if err := lockMailKeys(ctx, tx, "invite-by:"+userID, "invite-in:"+wsID, "to:"+mailbox); err != nil {
			return err
		}
		c, err := countInvites(ctx, tx, userID, wsID, mailbox)
		if err != nil {
			return err
		}
		if email, err = s.invites.allow(c); err != nil {
			return err
		}
		if email && s.mail.enabled() && !s.otherMails.take(ipKey(ip)) {
			return errMailIPThrottled
		}
		_, err = tx.Exec(ctx,
			`INSERT INTO invitations (id, workspace_id, email, role, token_hash, invited_by, expires_at) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			inv.ID, wsID, inv.Email, inv.Role, hash, userID, inv.ExpiresAt)
		return err
	})
	return email && err == nil, err
}

// --- password resets

// mayReset says whether an account sent lastHour reset links in the last hour, and
// lastDay in the last day, may get another.
func mayReset(lastHour, lastDay int) bool {
	return lastHour < resetsPerHour && lastDay < resetsPerDay
}

// recordReset stores a reset link with token hash for userID, unless the account had
// its share of them; it reports whether it did.
func (s *server) recordReset(ctx context.Context, userID, hash string) (recorded bool, err error) {
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := lockMailKeys(ctx, tx, "reset:"+userID); err != nil {
			return err
		}
		var lastHour, lastDay int
		if err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE created_at > now() - interval '1 hour'), count(*)
			FROM password_resets WHERE user_id = $1 AND created_at > now() - interval '1 day'`, userID).Scan(&lastHour, &lastDay); err != nil {
			return err
		}
		if !mayReset(lastHour, lastDay) {
			return nil
		}
		_, err := tx.Exec(ctx, `INSERT INTO password_resets (token_hash, user_id, expires_at) VALUES ($1, $2, $3)`,
			hash, userID, time.Now().Add(resetLifetime))
		recorded = err == nil
		return err
	})
	return recorded, err
}
