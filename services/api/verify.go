// Email verification. A password signup's address is unconfirmed until its owner uses a
// link sent there (tmv_..., working once, for a day, and only while the account still
// has that address). A password reset confirms it too, since its link went to the same
// place; an account made through GitHub starts confirmed from GitHub's verified primary
// email, and so does the first account on a new install.
//
// Unconfirmed accounts can sign in and use their own workspace, but can't accept
// invitations, link a GitHub account, invite people or create more workspaces, and
// GitHub sign-in never links to them by email (needVerified, auth.go).
//
// Whoever made an account isn't necessarily who owns its address: someone can sign up
// with another person's email before they do. So a link confirms plainly only for
// someone signed in as its account. Anyone else who opens it (the address's owner) must
// choose a new password, and confirming then signs the account out everywhere, so a
// stranger who made it loses it (confirmRule). Confirming never joins workspaces; the
// owner accepts invitations themselves.
//
// The confirmation page asks for a click rather than confirming on GET, so a mail
// scanner that opens links can't confirm an address for someone else. How many
// confirmation emails go out is limited (verify_limits.go).

package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

// Confirmation settings: how long a link works, and what links and tokens look like.
const (
	verifyLifetime  = 24 * time.Hour
	verifyLinkPath  = "/verify/"
	verifyTokenPref = "tmv_"
)

// errBadVerification is the one answer to a confirmation link that can't be used.
var errBadVerification = notFoundf("that confirmation link doesn't exist, was used, or expired; ask for a new one")

// errConfirmNeedsPassword asks someone who isn't signed in as a link's account for the
// new password that confirming without signing in takes.
var errConfirmNeedsPassword = &apiError{http.StatusForbidden,
	"sign in as the account this link is for to confirm it, or choose a new password for that account (which signs it out everywhere else)"}

// verification is a stored confirmation link, read when someone uses it.
type verification struct {
	SentTo       string    // the address the link went to
	AccountEmail string    // the account's address now
	ExpiresAt    time.Time // when the link stops working
	Used         bool      // it, or a later one, was used
}

// usable says whether v may confirm its account's address at now: unused, unexpired,
// and for the address the account still has.
func (v verification) usable(now time.Time) error {
	if v.Used || !now.Before(v.ExpiresAt) || v.SentTo == "" || !strings.EqualFold(v.SentTo, v.AccountEmail) {
		return errBadVerification
	}
	return nil
}

// confirmation is how someone uses a confirmation link: who they're signed in as, if
// anyone, and the new password they chose, if any.
type confirmation struct {
	SignedInAs  string // the ID of the account the request is signed in as, or ""
	NewPassword string
}

// confirmRule decides how c may use a link for account accountID. Signed in as that
// account, it just confirms. Otherwise confirming is an account recovery (recover):
// it takes a new password, and the account is signed out everywhere, so whoever made it
// keeps nothing once the address's owner confirms.
func confirmRule(accountID string, c confirmation) (recover bool, err error) {
	if accountID != "" && c.SignedInAs == accountID {
		return false, nil
	}
	switch {
	case c.NewPassword == "":
		return true, errConfirmNeedsPassword
	case len(c.NewPassword) < minPasswordLen:
		return true, badRequestf("passwords are at least %d characters", minPasswordLen)
	}
	return true, nil
}

// verifyToken accepts a confirmation token or the whole link.
func verifyToken(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, verifyLinkPath); i >= 0 {
		s = s[i+len(verifyLinkPath):]
	}
	return s
}

// sendVerification emails u a new confirmation link, unless u is confirmed already.
// Callers check the limits first (mayEmail).
func (s *server) sendVerification(ctx context.Context, u User) error {
	if u.EmailVerified {
		return nil
	}
	token, hash := newSecret(verifyTokenPref)
	if _, err := s.db.Exec(ctx, `INSERT INTO email_verifications (token_hash, user_id, email, expires_at) VALUES ($1, $2, $3, $4)`,
		hash, u.ID, u.Email, time.Now().Add(verifyLifetime)); err != nil {
		return err
	}
	subject, body := verifyEmail(s.dashboardURL + verifyLinkPath + token)
	s.mail.sendAsync(u.Email, subject, body)
	return nil
}

// resendVerification emails u another confirmation link for request r, within the
// limits on confirmation emails. A confirmed u gets none.
func (s *server) resendVerification(r *http.Request, u User) error {
	if u.EmailVerified {
		return nil
	}
	if err := s.mayEmail(r.Context(), clientIP(r), u.Email); err != nil {
		return err
	}
	return s.sendVerification(r.Context(), u)
}

// linkAccount is the account a still-usable confirmation token belongs to, read
// without using the token.
func (s *server) linkAccount(ctx context.Context, token string) (User, error) {
	var u User
	var v verification
	var now time.Time
	err := s.db.QueryRow(ctx, `SELECT v.email, v.expires_at, v.used_at IS NOT NULL, now(), `+userColumnsU+`
		FROM email_verifications v JOIN users u ON u.id = v.user_id WHERE v.token_hash = $1`,
		hashSecret(verifyToken(token))).Scan(append([]any{&v.SentTo, &v.ExpiresAt, &v.Used, &now}, scanUser(&u)...)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return u, errBadVerification
	}
	if err != nil {
		return u, err
	}
	v.AccountEmail = u.Email
	return u, v.usable(now)
}

// confirmEmail uses a confirmation token as c may (confirmRule): it confirms the
// account's address and retires its links. When recovered, it has also set c's new
// password, retired the account's reset links, and signed it out everywhere.
func (s *server) confirmEmail(ctx context.Context, token string, c confirmation) (u User, recovered bool, err error) {
	var hash []byte
	if c.NewPassword != "" && len(c.NewPassword) >= minPasswordLen {
		if hash, err = bcrypt.GenerateFromPassword([]byte(c.NewPassword), 12); err != nil {
			return u, false, err
		}
	}
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var v verification
		var now time.Time
		err := tx.QueryRow(ctx, `SELECT v.email, v.expires_at, v.used_at IS NOT NULL, now(), `+userColumnsU+`
			FROM email_verifications v JOIN users u ON u.id = v.user_id WHERE v.token_hash = $1 FOR UPDATE OF v, u`,
			hashSecret(verifyToken(token))).Scan(append([]any{&v.SentTo, &v.ExpiresAt, &v.Used, &now}, scanUser(&u)...)...)
		if errors.Is(err, pgx.ErrNoRows) {
			return errBadVerification
		}
		if err != nil {
			return err
		}
		v.AccountEmail = u.Email
		if err := v.usable(now); err != nil {
			return err
		}
		if recovered, err = confirmRule(u.ID, c); err != nil {
			return err
		}
		if err := markVerified(ctx, tx, &u); err != nil {
			return err
		}
		if !recovered {
			return nil
		}
		return recoverAccount(ctx, tx, u.ID, string(hash))
	})
	return u, recovered, err
}

// recoverAccount gives account userID a new password (its bcrypt hash), in tx, and
// takes away every other way into it: its reset links, sessions and API tokens.
func recoverAccount(ctx context.Context, tx pgx.Tx, userID, hash string) error {
	if _, err := tx.Exec(ctx, `UPDATE users SET password_hash = $2 WHERE id = $1`, userID, hash); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE password_resets SET used_at = now() WHERE user_id = $1 AND used_at IS NULL`, userID); err != nil {
		return err
	}
	return signOutEverywhere(ctx, tx, userID, "", "")
}

// markVerified confirms u's address in tx and retires its outstanding confirmation
// links. It joins nothing: invitations are accepted by their invitee.
func markVerified(ctx context.Context, tx pgx.Tx, u *User) error {
	if _, err := tx.Exec(ctx, `UPDATE users SET email_verified = true WHERE id = $1`, u.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE email_verifications SET used_at = now() WHERE user_id = $1 AND used_at IS NULL`, u.ID); err != nil {
		return err
	}
	u.EmailVerified = true
	return nil
}

// signedInAs is the ID of the account request r is signed in as (by API token or
// session), or "" if none. Public routes use it; they aren't signed in by protect.
func (s *server) signedInAs(r *http.Request) string {
	if u, _, _, err := s.userForRequest(r); err == nil {
		return u.ID
	}
	return ""
}

// handleVerifyEmail takes {"token", "password"?} (the token or the link) and confirms
// its account's address. Without the account's API token, it takes a new password and
// signs the account out everywhere (confirmRule).
func (s *server) handleVerifyEmail(w http.ResponseWriter, r *http.Request) {
	var req struct{ Token, Password string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	u, recovered, err := s.confirmEmail(r.Context(), req.Token, confirmation{SignedInAs: s.signedInAs(r), NewPassword: req.Password})
	if err != nil {
		writeErr(w, err)
		return
	}
	s.auditAs(r, u, "", "account.email_verified", u.Email, http.StatusOK, map[string]any{"recovered": recovered})
	writeJSON(w, http.StatusOK, u)
}

// handleResendVerification emails the signed-in user a new confirmation link.
func (s *server) handleResendVerification(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	if p.User.EmailVerified {
		writeErr(w, conflictf("%s is already confirmed", p.User.Email))
		return
	}
	if err := s.resendVerification(r, p.User); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "a confirmation link is on its way to " + p.User.Email})
}

// pageVerifyPending tells a signed-in user with an unconfirmed address, and nothing to
// work in yet, to check their inbox.
func (s *server) pageVerifyPending(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	if p.User.EmailVerified {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	render(w, verifyPage, map[string]any{"Title": "Confirm your email", "Pending": p.User.Email,
		"Flash": r.URL.Query().Get("flash"), "FormErr": r.URL.Query().Get("error")})
}

// pageVerify shows a confirmation link's page: a button to confirm for someone signed
// in as its account, and otherwise the choice of signing in or choosing a new password.
func (s *server) pageVerify(w http.ResponseWriter, r *http.Request) {
	u, err := s.linkAccount(r.Context(), r.PathValue("token"))
	if err != nil {
		pageErr(w, err)
		return
	}
	s.renderVerify(w, r.PathValue("token"), u, s.signedInAs(r) == u.ID, "")
}

// renderVerify draws a confirmation link's page for account u; mine says the browser
// is signed in as u, and errMsg is why the last try failed.
func (s *server) renderVerify(w http.ResponseWriter, token string, u User, mine bool, errMsg string) {
	render(w, verifyPage, map[string]any{"Title": "Confirm your email", "Token": token, "Email": u.Email, "Mine": mine,
		"Err": errMsg, "SignIn": "/login?" + url.Values{"next": {verifyLinkPath + token}}.Encode()})
}

// actionVerify uses a confirmation link from its page. Someone not signed in as its
// account chooses a new password, is signed in with it, and the account's other sessions
// and tokens end; a refused password shows the form again.
func (s *server) actionVerify(w http.ResponseWriter, r *http.Request) {
	token, me := r.PathValue("token"), s.signedInAs(r)
	u, recovered, err := s.confirmEmail(r.Context(), token, confirmation{SignedInAs: me, NewPassword: r.FormValue("password")})
	var ae *apiError
	if errors.As(err, &ae) && (ae == errConfirmNeedsPassword || ae.status == http.StatusBadRequest) {
		if u, lerr := s.linkAccount(r.Context(), token); lerr == nil {
			w.WriteHeader(ae.status)
			s.renderVerify(w, token, u, false, ae.msg)
			return
		}
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	s.auditAs(r, u, "", "account.email_verified", u.Email, http.StatusOK, map[string]any{"recovered": recovered})
	if recovered {
		if err := s.startSession(w, r, u); err != nil {
			pageErr(w, err)
			return
		}
	}
	render(w, verifyPage, map[string]any{"Title": "Email confirmed", "Done": u.Email, "Recovered": recovered})
}

// actionResendVerification emails the signed-in user a new confirmation link, and goes
// back to the page they asked from.
func (s *server) actionResendVerification(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	err := s.resendVerification(r, p.User)
	done(w, r, backTo(r, refererPath(r)), err, "Sent. Check your inbox for the link.")
}

// refererPath is the page on this site a form was sent from, or the home page.
func refererPath(r *http.Request) string {
	ref, err := url.Parse(r.Referer())
	if err != nil || ref.Path == "" {
		return "/"
	}
	return safeNext(ref.Path)
}

// verifyPage is the confirmation pages' template.
var verifyPage = page(dashboardFile("templates/verify.html"))
