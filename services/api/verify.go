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
// someone signed in as its account, or partway signed in: a pending sign-in of its
// account in the same browser (or, through the API, with its challenge), which had the
// password and now the link, and so has proved the address for enrolling a first
// second factor (email_codes.go). Anyone else who opens it (the address's owner) must
// choose a new password, and confirming then signs the account out everywhere, so a
// stranger who made it loses it (confirmRule). It also takes the account out of every
// workspace it's in, since whoever made it built or joined them, and gives the owner an
// empty workspace of their own instead (leaveWorkspaces). Confirming never joins
// workspaces; the owner accepts invitations themselves.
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
	"sign in as the account this link is for to confirm it, or choose a new password for that account (which signs it out everywhere else and takes it out of its workspaces)"}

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
// Callers check the limits first (mayEmail); the address's limit holds even for
// requests racing each other (recordVerification).
func (s *server) sendVerification(ctx context.Context, u User) error {
	if u.EmailVerified {
		return nil
	}
	token, hash := newSecret(verifyTokenPref)
	if err := s.recordVerification(ctx, u, hash); err != nil {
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
	if err := s.mayEmailAccount(r.Context(), clientIP(r), u.Email, u.ID); err != nil {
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
// account's address and retires its links. When recovered, it has also recovered the
// account for c (recoverAccount), and the workspaces that suspended are stopped.
func (s *server) confirmEmail(ctx context.Context, token string, c confirmation) (u User, recovered bool, err error) {
	// The link, and whether using it recovers the account, are checked, and attempts on
	// its account limited, before the new password is hashed: hashing takes a while, and
	// anyone can send any token.
	if u, err = s.linkAccount(ctx, token); err != nil {
		return u, false, err
	}
	if c.NewPassword != "" {
		if err = s.authLimits.account(u.ID); err != nil {
			return u, false, err
		}
	}
	if recovered, err = confirmRule(u.ID, c); err != nil {
		return u, recovered, err
	}
	var hash string
	if recovered {
		if hash, err = hashPassword(ctx, c.NewPassword); err != nil {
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
		if recovered && hash == "" {
			return errBadVerification // the link changed hands since it was checked
		}
		if err := markVerified(ctx, tx, &u); err != nil {
			return err
		}
		if !recovered {
			return nil
		}
		return recoverAccount(ctx, tx, &u, hash)
	})
	if err == nil && recovered {
		s.revoked(u.ID)
		go s.stopSuspendedWorkspaces()
	}
	return u, recovered, err
}

// recoverAccount gives account u a new password (its bcrypt hash), in tx, and takes away
// everything whoever made it kept: its reset links, second factors and recovery codes
// (whoever made it enrolled them; the owner enrolls afresh), sessions and API tokens,
// and its workspaces (leaveWorkspaces). Its GitHub sign-in links are deleted if whoever
// made it may not own its address (recoverable), and otherwise marked unconfirmed. It
// moves u's credentials epoch on, so a
// sign-in already under way can't add a credential after, and sets u.Epoch to the new one.
func recoverAccount(ctx context.Context, tx querier, u *User, hash string) error {
	// The name too, for an account whoever made it may have chosen it for (recoverable).
	name, _, _ := strings.Cut(u.Email, "@")
	if _, err := tx.Exec(ctx, `UPDATE users SET password_hash = $2, name = CASE WHEN recoverable THEN $3 ELSE name END WHERE id = $1`,
		u.ID, hash, name); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE password_resets SET used_at = now() WHERE user_id = $1 AND used_at IS NULL`, u.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM user_identities WHERE user_id = $1 AND (SELECT recoverable FROM users WHERE id = $1)`, u.ID); err != nil {
		return err
	}
	if err := unconfirmIdentities(ctx, tx, u.ID); err != nil {
		return err
	}
	if err := deleteFactors(ctx, tx, u.ID); err != nil {
		return err
	}
	if err := leaveWorkspaces(ctx, tx, *u); err != nil {
		return err
	}
	var err error
	u.Epoch, err = signOutEverywhere(ctx, tx, u.ID, "", "")
	return err
}

// leaveWorkspacesSQL takes account $1, if it's recoverable (an unconfirmed password
// signup: whoever made it may not own its address), out of every workspace it's in.
// Those it leaves with no members are suspended: nobody sees them any more, their
// GitHub installations, notification channels and pending invitations go, so nothing
// more is deployed or sent from them, and their services are stopped (suspend.go). The
// invitations it sent to the others are expired: their sender is no longer a member. An account that had one suspended may create a
// workspace of its own, even on an invite-only install, so its owner isn't left with
// none. It answers how many were suspended, and whether the account may create one.
const leaveWorkspacesSQL = `WITH left_ws AS (
		DELETE FROM memberships WHERE user_id = $1 AND (SELECT recoverable FROM users WHERE id = $1) RETURNING workspace_id
	), suspended AS (
		UPDATE workspaces w SET suspended_at = now()
		WHERE w.id IN (SELECT workspace_id FROM left_ws)
		  AND NOT EXISTS (SELECT 1 FROM memberships m WHERE m.workspace_id = w.id AND m.user_id <> $1)
		RETURNING w.id
	), gh AS (
		DELETE FROM github_installations WHERE workspace_id IN (SELECT id FROM suspended)
	), channels AS (
		DELETE FROM notification_channels WHERE workspace_id IN (SELECT id FROM suspended)
	), invites AS (
		DELETE FROM invitations WHERE workspace_id IN (SELECT id FROM suspended) AND accepted_at IS NULL
	), sent AS (
		UPDATE invitations SET expires_at = now()
		WHERE invited_by = $1 AND workspace_id IN (SELECT workspace_id FROM left_ws) AND workspace_id NOT IN (SELECT id FROM suspended)
		  AND accepted_at IS NULL AND expires_at > now()
	), allow AS (
		UPDATE users SET creates_workspaces = true WHERE id = $1 AND EXISTS (SELECT 1 FROM suspended)
	)
	SELECT (SELECT count(*) FROM suspended), (SELECT creates_workspaces OR operator FROM users WHERE id = $1)`

// leaveWorkspaces takes account u, being recovered, out of every workspace it's in
// (leaveWorkspacesSQL). Whoever made the account built those workspaces or was invited
// into them: an account with an unconfirmed address can't accept invitations
// (needVerified), so none of its memberships came from an invitation its owner
// accepted. The owner accepts their invitations again themselves, and makes a new
// workspace when they next sign in (the dashboard asks them to): not here, where a
// request of whoever made the account, already under way, could still reach it.
func leaveWorkspaces(ctx context.Context, tx querier, u User) error {
	var suspended int
	var creates bool
	return tx.QueryRow(ctx, leaveWorkspacesSQL, u.ID).Scan(&suspended, &creates)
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

// signedInAs is the ID of the account request r, to a public dashboard or API route, is
// signed in as for acting on (publicUser), or "" if none.
func (s *server) signedInAs(r *http.Request, dashboard bool) string {
	if u, err := s.publicUser(r, dashboard); err == nil {
		return u.ID
	}
	return ""
}

// confirmer is who uses a confirmation link from request r: the account it's signed in
// as (signedInAs), or else the account of the pending sign-in it carries (the
// browser's cookie on a dashboard route, challenge on an API one), with that sign-in's
// hash; or nobody.
func (s *server) confirmer(r *http.Request, dashboard bool, challenge string) (userID, pending string) {
	if id := s.signedInAs(r, dashboard); id != "" {
		return id, ""
	}
	if dashboard {
		if c, err := s.pendingCredential(r); err == nil {
			return c.User.ID, c.PendingHash
		}
		return "", ""
	}
	if p, err := s.pendingChallenge(r.Context(), challenge); challenge != "" && err == nil {
		return p.User.ID, p.Hash
	}
	return "", ""
}

// provedByLink records that pending sign-in pending (a hash, or "" for none) proved its
// account's address by using a confirmation link that didn't recover the account. A
// sign-in that ended meanwhile is no error: the address is confirmed all the same.
func (s *server) provedByLink(r *http.Request, pending string, recovered bool) error {
	if pending == "" || recovered {
		return nil
	}
	if err := proveEmail(r.Context(), s.db, pending); err != errChallengeGone {
		return err
	}
	return nil
}

// verifyRequest confirms an address: the link's token (or the whole link), a new
// password when confirming without being its account (confirmRule), and the challenge
// of the account's pending sign-in, if any, which confirming proves the address for.
type verifyRequest struct {
	Token     string `json:"token"`
	Password  string `json:"password,omitempty"`
	Challenge string `json:"challenge,omitempty"`
}

// handleVerifyEmail takes a verifyRequest and confirms the link's account's address.
// Without the account's API token or the challenge of its pending sign-in, it takes a
// new password and signs the account out everywhere (confirmRule).
func (s *server) handleVerifyEmail(w http.ResponseWriter, r *http.Request) {
	var req verifyRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	me, pending := s.confirmer(r, false, req.Challenge)
	u, recovered, err := s.confirmEmail(r.Context(), req.Token, confirmation{SignedInAs: me, NewPassword: req.Password})
	if err == nil {
		err = s.provedByLink(r, pending, recovered)
	}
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
	me, _ := s.confirmer(r, true, "")
	s.renderVerify(w, r.PathValue("token"), u, me == u.ID, "")
}

// renderVerify draws a confirmation link's page for account u; mine says the browser
// is signed in as u, and errMsg is why the last try failed.
func (s *server) renderVerify(w http.ResponseWriter, token string, u User, mine bool, errMsg string) {
	render(w, verifyPage, map[string]any{"Title": "Confirm your email", "Token": token, "Email": u.Email, "Mine": mine,
		"Err": errMsg, "SignIn": "/login?" + url.Values{"next": {verifyLinkPath + token}}.Encode()})
}

// actionVerify uses a confirmation link from its page. A browser partway signed in to
// its account goes on to enroll its first second factor. Someone not signed in as its
// account chooses a new password, goes on to sign in with it (enrolling a second factor,
// with no emailed code since the link came from the address: recovering the account
// removed its old ones), and the account's other sessions and tokens end; a refused
// password shows the form again.
func (s *server) actionVerify(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	me, pending := s.confirmer(r, true, "")
	u, recovered, err := s.confirmEmail(r.Context(), token, confirmation{SignedInAs: me, NewPassword: r.FormValue("password")})
	if err == nil {
		err = s.provedByLink(r, pending, recovered)
	}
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
	to := "/"
	if pending != "" {
		to = "/login/enroll"
	}
	if recovered {
		if to, err = s.startPending(w, r, u, viaPassword, "/", true); err != nil {
			pageErr(w, err)
			return
		}
	}
	render(w, verifyPage, map[string]any{"Title": "Email confirmed", "Done": u.Email, "Recovered": recovered, "Continue": to})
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
