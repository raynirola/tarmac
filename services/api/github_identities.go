// GitHub sign-in links (user_identities) and whether they're confirmed. A password reset
// or a recovery marks every link of the account unconfirmed: whoever had the account may
// have linked their own GitHub account as a way back in, but deleting the links would
// cut off owners whose GitHub email differs from their account's. Signing in through an
// unconfirmed link (identityRule) confirms it when GitHub's verified primary email is
// the account's confirmed one, or when its owner is already signed in in that browser;
// otherwise the browser is sent to sign in with the password (both factors), then asked
// "Keep signing in with GitHub as X?", which only a POST from the same browser
// (confirmIdentityCookie) answers. Every write of a link is made only while the account
// is at the credentials epoch that authorised it, so a flow begun before a reset can't
// link or confirm anything after it. Recovering an account its owner may not have made
// (recoverable) deletes its links instead. The account page lists the links and lets
// their owner remove one.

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

// linkIdentity links GitHub user gu to tarmac user u, confirmed, for signing in:
// every caller has proved it's the account's owner (signed in, or GitHub's verified
// email is the account's confirmed one). An unconfirmed link of u to another GitHub
// account gives way to it. It fails if u is linked, confirmed, to another GitHub
// account, or if u was signed out everywhere since it was read (errCredentialsChanged);
// if gu is linked to another user, that link stays, without an error.
func (s *server) linkIdentity(ctx context.Context, u User, gu ghUser) error {
	subject := strconv.FormatInt(gu.ID, 10)
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := atEpoch(ctx, tx, u); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM user_identities WHERE provider = 'github' AND user_id = $1 AND subject <> $2 AND NOT confirmed`,
			u.ID, subject); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO user_identities (provider, subject, user_id, login, confirmed) VALUES ('github', $1, $2, $3, true)
			ON CONFLICT (provider, subject) DO UPDATE SET login = EXCLUDED.login, confirmed = true WHERE user_identities.user_id = EXCLUDED.user_id`,
			subject, u.ID, gu.Login)
		return err
	})
}

// atEpoch locks u's row for share, in tx, if u is still at the credentials epoch it was
// read at, and fails with errCredentialsChanged if not.
func atEpoch(ctx context.Context, tx querier, u User) error {
	tag, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 AND credentials_epoch = $2 FOR SHARE`, u.ID, u.Epoch)
	return credentialWritten(tag, err)
}

// confirmIdentity confirms the GitHub link subject of u, if u is still at the
// credentials epoch it was read at.
func (s *server) confirmIdentity(ctx context.Context, u User, subject string) error {
	tag, err := s.db.Exec(ctx, `UPDATE user_identities SET confirmed = true WHERE provider = 'github' AND subject = $1 AND user_id = $2
		AND EXISTS (SELECT 1 FROM users WHERE id = $2 AND credentials_epoch = $3 FOR SHARE)`, subject, u.ID, u.Epoch)
	return credentialWritten(tag, err)
}

// unconfirmIdentities marks every GitHub link of userID unconfirmed, in tx.
func unconfirmIdentities(ctx context.Context, tx querier, userID string) error {
	_, err := tx.Exec(ctx, `UPDATE user_identities SET confirmed = false WHERE user_id = $1`, userID)
	return err
}

// --- confirming with the password

// confirmIdentityCookie holds, in the browser that signed in with GitHub, the nonce of
// an unconfirmed link waiting for its owner to sign in with the password and keep it.
// Only that browser can confirm the link: a link sent to someone else can't make them
// confirm a stranger's GitHub account. Over HTTPS it's a __Host- cookie (Path=/), which
// no other host, not even a sibling subdomain, can set.
const confirmIdentityCookie = "tarmac_github_confirm"

// identityConfirmPath is the page that asks "Keep signing in with GitHub as X?".
const identityConfirmPath = "/account/github/confirm"

// identityConfirmation is an unconfirmed GitHub link waiting for its account's owner,
// and where the browser goes after.
type identityConfirmation struct {
	userID, subject, login, next string
	expires                      time.Time
}

// askPasswordForIdentity sends the browser that signed in through GitHub account gu's
// unconfirmed link to account u to the sign-in page, and from there, once signed in,
// to the page that asks whether to keep the link (pageConfirmPendingIdentity), then on
// to next.
func (s *server) askPasswordForIdentity(w http.ResponseWriter, r *http.Request, u User, gu ghUser, next string) {
	nonce, _ := newSecret("")
	s.oauthStates.Store(nonce, identityConfirmation{userID: u.ID, subject: strconv.FormatInt(gu.ID, 10), login: gu.Login,
		next: safeNext(next), expires: time.Now().Add(10 * time.Minute)})
	setCookie(w, r, &http.Cookie{Name: confirmIdentityCookie, Value: nonce, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 600})
	http.Redirect(w, r, "/login?next="+url.QueryEscape(identityConfirmPath), http.StatusSeeOther)
}

// pendingIdentity is the unconfirmed link the browser r came from is confirming, if any.
func (s *server) pendingIdentity(r *http.Request) (nonce string, c identityConfirmation, ok bool) {
	nonce, ok = requestCookie(r, confirmIdentityCookie)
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

// pendingIdentityFor is the link the browser is confirming, if it's signed-in user
// u's; one that isn't is used up.
func (s *server) pendingIdentityFor(w http.ResponseWriter, r *http.Request, u User) (nonce string, c identityConfirmation, ok bool) {
	nonce, c, ok = s.pendingIdentity(r)
	if ok && c.userID != u.ID {
		s.dropPendingIdentity(w, r, nonce)
		return "", c, false
	}
	return nonce, c, ok
}

// dropPendingIdentity forgets a confirmation and clears its cookie.
func (s *server) dropPendingIdentity(w http.ResponseWriter, r *http.Request, nonce string) {
	s.oauthStates.Delete(nonce)
	clearCookie(w, r, confirmIdentityCookie)
}

// pageConfirmPendingIdentity asks the signed-in user whether to keep signing in with
// the GitHub account they came from. With none waiting, it goes to the account page.
func (s *server) pageConfirmPendingIdentity(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	_, c, ok := s.pendingIdentityFor(w, r, p.User)
	if !ok {
		http.Redirect(w, r, "/account", http.StatusSeeOther)
		return
	}
	render(w, confirmGitHubPage, map[string]any{"Title": "Keep signing in with GitHub?", "Login": c.login})
}

// actionConfirmPendingIdentity answers that question: keep=yes confirms the link, at
// the session's credentials epoch; anything else leaves it unconfirmed. Either way the
// confirmation is used up and the browser goes on to where it was going.
func (s *server) actionConfirmPendingIdentity(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	nonce, c, ok := s.pendingIdentityFor(w, r, p.User)
	if !ok {
		done(w, r, "/account", badRequestf("that GitHub sign-in expired; sign in with GitHub again"), "")
		return
	}
	s.dropPendingIdentity(w, r, nonce)
	if r.FormValue("keep") != "yes" {
		http.Redirect(w, r, c.next, http.StatusSeeOther)
		return
	}
	if err := s.confirmIdentity(r.Context(), p.User, c.subject); err != nil {
		done(w, r, "/account", err, "")
		return
	}
	auditNote(r.Context(), "github", c.login)
	http.Redirect(w, r, c.next, http.StatusSeeOther)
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
