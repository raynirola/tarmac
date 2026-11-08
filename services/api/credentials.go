// Credential writes and the credentials epoch. Signing an account out everywhere (a
// password change, a reset, or recovering it by confirming its address) deletes its
// sessions and API tokens, but a sign-in that had already checked its password, or a
// request already authenticated by a session or token, could otherwise write a new
// credential just after. So every account has a credentials epoch, which signing out
// everywhere moves on, and every credential write carries the epoch read when its
// request was authenticated (User.Epoch): a session or token is only inserted, and a
// password only changed, while the account is still at that epoch.
//
// The writes lock the account's row (FOR SHARE, or the UPDATE's own lock), so one racing
// a sign-out either waits for it and then finds the epoch moved on, or commits first and
// is deleted by it.

package main

import (
	"context"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// querier is a pool or a transaction: what credential writes, and recovering an
// account, need.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// errCredentialsChanged refuses a credential write for an account that was signed out
// everywhere after the request was authenticated.
var errCredentialsChanged = &apiError{http.StatusUnauthorized, "this account was signed out everywhere while that was happening; sign in again"}

// insertSession stores a session (its hash) for u, lasting until expires, if u is still
// at the epoch it was read at.
func insertSession(ctx context.Context, db querier, u User, hash string, expires time.Time) error {
	tag, err := db.Exec(ctx, `INSERT INTO sessions (token_hash, user_id, expires_at)
		SELECT $1, id, $3 FROM users WHERE id = $2 AND credentials_epoch = $4 FOR SHARE`, hash, u.ID, expires, u.Epoch)
	return credentialWritten(tag, err)
}

// newToken is an API token to store: its ID, name, secret's hash, scope and expiry, and
// when its user proved both factors to get it (nil for a token not made by signing in).
type newToken struct {
	ID, Name, Hash string
	Scope          tokenScope
	Expires        time.Time
	VerifiedAt     *time.Time
}

// insertAPIToken stores API token t for u, if u is still at the epoch it was read at.
func insertAPIToken(ctx context.Context, db querier, u User, t newToken) error {
	tag, err := db.Exec(ctx, `INSERT INTO api_tokens (id, user_id, name, token_hash, scope, expires_at, verified_at)
		SELECT $1, id, $3, $4, $6, $7, $8 FROM users WHERE id = $2 AND credentials_epoch = $5 FOR SHARE`,
		t.ID, u.ID, t.Name, t.Hash, u.Epoch, string(t.Scope), t.Expires, t.VerifiedAt)
	return credentialWritten(tag, err)
}

// setPassword sets u's password (its bcrypt hash), if u is still at the epoch it was
// read at. Callers sign the account out everywhere after, in the same transaction.
func setPassword(ctx context.Context, db querier, u User, hash string) error {
	tag, err := db.Exec(ctx, `UPDATE users SET password_hash = $2 WHERE id = $1 AND credentials_epoch = $3`, u.ID, hash, u.Epoch)
	return credentialWritten(tag, err)
}

// credentialWritten is a credential write's outcome: refused when it wrote nothing,
// because the account's epoch moved on (or the account is gone).
func credentialWritten(tag pgconn.CommandTag, err error) error {
	if err == nil && tag.RowsAffected() == 0 {
		return errCredentialsChanged
	}
	return err
}

// signOutEverywhere moves a user's credentials epoch on, ends their dashboard sessions
// and the sign-ins waiting for a second factor, and revokes their API tokens, all but keepSession (a session's secret) and keepToken
// (a token's ID), when given. It returns the new epoch. The epoch moves first, so the
// account's row is locked before anything is deleted (see the top of this file).
func signOutEverywhere(ctx context.Context, db querier, userID, keepSession, keepToken string) (epoch int64, err error) {
	if err := db.QueryRow(ctx, `UPDATE users SET credentials_epoch = credentials_epoch + 1 WHERE id = $1 RETURNING credentials_epoch`,
		userID).Scan(&epoch); err != nil {
		return 0, err
	}
	if _, err := db.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1 AND token_hash <> $2`, userID, keepHash(keepSession)); err != nil {
		return 0, err
	}
	if _, err := db.Exec(ctx, `DELETE FROM pending_sign_ins WHERE user_id = $1`, userID); err != nil {
		return 0, err
	}
	_, err = db.Exec(ctx, `DELETE FROM api_tokens WHERE user_id = $1 AND id <> $2`, userID, keepToken)
	return epoch, err
}

// keepHash is the stored hash of a session to keep, or "" (which no session has) to
// keep none.
func keepHash(session string) string {
	if session == "" {
		return ""
	}
	return hashSecret(session)
}
