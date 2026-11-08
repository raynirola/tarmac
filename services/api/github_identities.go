// GitHub sign-in links (user_identities) and whether they're confirmed. A password reset
// or a recovery marks every link of the account unconfirmed: whoever had the account may
// have linked their own GitHub account as a way back in, but deleting the links would
// cut off owners whose GitHub email differs from their account's. Signing in through an
// unconfirmed link (identityRule) confirms it when GitHub's verified primary email is
// the account's confirmed one, or when its owner is already signed in in that browser;
// otherwise the account's password is asked for once, on the sign-in page, in the same
// browser (confirmIdentityCookie), and confirms it. Recovering an account its owner may
// not have made (recoverable) deletes its links instead. The account page lists the
// links and lets their owner remove one.

package main

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// identityStep is what signing in through a linked GitHub account does.
type identityStep int

const (
	identitySignsIn       identityStep = iota // it's confirmed: it signs in
	identityConfirms                          // it signs in, and is confirmed from now on
	identityNeedsPassword                     // the account's password is needed first
)

// identityRule decides what signing in through a GitHub account linked to account u
// does, given whether the link is confirmed, the GitHub account's verified primary email
// and who's signed in in the browser (current, or nil). An unconfirmed link is confirmed
// by its owner signing in (already, or with the password), or by GitHub vouching for the
// account's own confirmed email, which a reset link proves no more than.
func identityRule(confirmed bool, u User, githubEmail string, current *User) identityStep {
	switch {
	case confirmed:
		return identitySignsIn
	case current != nil && current.ID == u.ID:
		return identityConfirms
	case u.EmailVerified && githubEmail != "" && strings.EqualFold(strings.TrimSpace(githubEmail), u.Email):
		return identityConfirms
	}
	return identityNeedsPassword
}

// errIdentityNeedsPassword refuses a sign-in through an unconfirmed GitHub link until
// the account's password confirms it (in the browser: askPasswordForIdentity).
var errIdentityNeedsPassword = &apiError{http.StatusForbidden,
	"sign in with your password once before using this GitHub account again: use Sign in with GitHub in the browser"}

// linkIdentity links GitHub user gu to tarmac user userID, confirmed, for signing in:
// every caller has proved it's the account's owner (signed in, or GitHub's verified
// email is the account's confirmed one). An unconfirmed link of userID to another
// GitHub account gives way to it. It fails if userID is linked, confirmed, to another
// GitHub account; if gu is linked to another user, that link stays, without an error.
func (s *server) linkIdentity(ctx context.Context, userID string, gu ghUser) error {
	subject := strconv.FormatInt(gu.ID, 10)
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM user_identities WHERE provider = 'github' AND user_id = $1 AND subject <> $2 AND NOT confirmed`,
			userID, subject); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO user_identities (provider, subject, user_id, login, confirmed) VALUES ('github', $1, $2, $3, true)
			ON CONFLICT (provider, subject) DO UPDATE SET login = EXCLUDED.login, confirmed = true WHERE user_identities.user_id = EXCLUDED.user_id`,
			subject, userID, gu.Login)
		return err
	})
}

// confirmIdentity confirms the GitHub link subject of userID.
func (s *server) confirmIdentity(ctx context.Context, userID, subject string) error {
	_, err := s.db.Exec(ctx, `UPDATE user_identities SET confirmed = true WHERE provider = 'github' AND subject = $1 AND user_id = $2`, subject, userID)
	return err
}

// unconfirmIdentities marks every GitHub link of userID unconfirmed, in tx.
func unconfirmIdentities(ctx context.Context, tx querier, userID string) error {
	_, err := tx.Exec(ctx, `UPDATE user_identities SET confirmed = false WHERE user_id = $1`, userID)
	return err
}

// --- confirming with the password

// confirmIdentityCookie holds, in the browser that signed in with GitHub, the nonce of
// an unconfirmed link waiting for the account's password. Only the sign-in page gets
// it, so only that browser can confirm the link: a link sent to someone else can't make
// them confirm a stranger's GitHub account with their password.
const confirmIdentityCookie = "tarmac_github_confirm"

// identityConfirmation is an unconfirmed GitHub link waiting for its account's password.
type identityConfirmation struct {
	userID, subject, login string
	expires                time.Time
}

// askPasswordForIdentity sends the browser that signed in through GitHub account gu's
// unconfirmed link to account u to the sign-in page, which asks for u's password and
// confirms the link (confirmPendingIdentity), then goes on to next.
func (s *server) askPasswordForIdentity(w http.ResponseWriter, r *http.Request, u User, gu ghUser, next string) {
	nonce, _ := newSecret("")
	s.oauthStates.Store(nonce, identityConfirmation{userID: u.ID, subject: strconv.FormatInt(gu.ID, 10), login: gu.Login,
		expires: time.Now().Add(10 * time.Minute)})
	setCookie(w, r, &http.Cookie{Name: confirmIdentityCookie, Value: nonce, Path: "/login", HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 600})
	http.Redirect(w, r, "/login?next="+url.QueryEscape(next), http.StatusSeeOther)
}

// pendingIdentity is the unconfirmed link the browser r came from is confirming, if any.
func (s *server) pendingIdentity(r *http.Request) (nonce string, c identityConfirmation, ok bool) {
	nonce, ok = requestCookie(r, confirmIdentityCookie, "/login")
	if !ok || nonce == "" {
		return "", c, false
	}
	v, _ := s.oauthStates.Load(nonce)
	if c, ok = v.(identityConfirmation); !ok || time.Now().After(c.expires) {
		return "", c, false
	}
	return nonce, c, true
}

// pendingIdentityLogin is the GitHub username of the link the sign-in page is asking
// the password for, or "".
func (s *server) pendingIdentityLogin(r *http.Request) string {
	if _, c, ok := s.pendingIdentity(r); ok {
		return c.login
	}
	return ""
}

// confirmPendingIdentity confirms the link the browser was asked the password for, now
// that u signed in with it there, if the link is u's. It's used up either way.
func (s *server) confirmPendingIdentity(w http.ResponseWriter, r *http.Request, u User) {
	nonce, c, ok := s.pendingIdentity(r)
	if !ok {
		return
	}
	s.oauthStates.Delete(nonce)
	clearCookie(w, r, confirmIdentityCookie, "/login")
	if c.userID != u.ID {
		return
	}
	if err := s.confirmIdentity(r.Context(), u.ID, c.subject); err != nil {
		return // they can sign in with GitHub and be asked again
	}
	s.auditAs(r, u, "", "account.github_confirmed", u.Email, http.StatusOK, map[string]any{"github": c.login})
}

// --- the account page

// linkedIdentity is a GitHub account linked to the signed-in user, for the account page.
type linkedIdentity struct {
	Subject, Login string
	Confirmed      bool
	CreatedAt      time.Time
}

// identities lists the GitHub accounts linked to userID.
func (s *server) identities(ctx context.Context, userID string) ([]linkedIdentity, error) {
	rows, err := s.db.Query(ctx, `SELECT subject, login, confirmed, created_at FROM user_identities
		WHERE provider = 'github' AND user_id = $1 ORDER BY created_at`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (linkedIdentity, error) {
		var i linkedIdentity
		return i, row.Scan(&i.Subject, &i.Login, &i.Confirmed, &i.CreatedAt)
	})
}

// errLastSignIn refuses to remove the only way into an account without a password.
var errLastSignIn = badRequestf("set a password first, so you can still sign in")

// removeIdentity unlinks GitHub account subject from user u, unless u has no password
// to sign in with instead.
func (s *server) removeIdentity(ctx context.Context, u User, subject string) error {
	has, err := s.hasPassword(ctx, u.ID)
	if err != nil {
		return err
	}
	if !has {
		return errLastSignIn
	}
	tag, err := s.db.Exec(ctx, `DELETE FROM user_identities WHERE provider = 'github' AND user_id = $1 AND subject = $2`, u.ID, subject)
	if err == nil && tag.RowsAffected() == 0 {
		err = notFoundf("that GitHub account isn't linked")
	}
	return err
}

// actionRemoveIdentity unlinks a GitHub account from the account page.
func (s *server) actionRemoveIdentity(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	err := s.removeIdentity(r.Context(), p.User, r.PathValue("subject"))
	done(w, r, "/account", err, "GitHub account removed.")
}
