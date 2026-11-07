// Email verification. A password signup's address is unconfirmed until its owner uses a
// link sent there (tmv_..., working once, for a day, and only while the account still
// has that address). A password reset confirms it too, since its link went to the same
// place; an account made through GitHub starts confirmed from GitHub's verified primary
// email, and so does the first account on a new install.
//
// Unconfirmed accounts can sign in and use their own workspace, but can't accept
// invitations, link a GitHub account, invite people or create more workspaces, and
// GitHub sign-in never links to them by email (needVerified, auth.go). Confirming joins
// the workspaces that invited the address.
//
// The confirmation page asks for a click rather than confirming on GET, so a mail
// scanner that opens links can't confirm an address for someone else.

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

// Confirmation settings: how long a link works, how many an account gets an hour, and
// what links and tokens look like.
const (
	verifyLifetime  = 24 * time.Hour
	verifiesPerHour = 3 // per account; more are refused until the hour passes
	verifyLinkPath  = "/verify/"
	verifyTokenPref = "tmv_"
)

// errBadVerification is the one answer to a confirmation link that can't be used.
var errBadVerification = notFoundf("that confirmation link doesn't exist, was used, or expired; ask for a new one")

// errVerifyThrottled refuses another confirmation email too soon after the last few.
var errVerifyThrottled = &apiError{http.StatusTooManyRequests, "we sent a few confirmation emails already; check your inbox and spam folder, or try again in an hour"}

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

// verifyToken accepts a confirmation token or the whole link.
func verifyToken(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, verifyLinkPath); i >= 0 {
		s = s[i+len(verifyLinkPath):]
	}
	return s
}

// mayResend says whether an account that was sent recent confirmation emails in the last
// hour may get another.
func mayResend(recent int) bool { return recent < verifiesPerHour }

// sendVerification emails u a new confirmation link, unless u is confirmed already. Too
// many in an hour is errVerifyThrottled.
func (s *server) sendVerification(ctx context.Context, u User) error {
	if u.EmailVerified {
		return nil
	}
	var recent int
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM email_verifications WHERE user_id = $1 AND created_at > now() - interval '1 hour'`,
		u.ID).Scan(&recent); err != nil {
		return err
	}
	if !mayResend(recent) {
		return errVerifyThrottled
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

// confirmEmail uses a confirmation token: it confirms the account's address, retires
// its other links, and joins the workspaces that invited the address.
func (s *server) confirmEmail(ctx context.Context, token string) (User, error) {
	var u User
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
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
		if _, err := tx.Exec(ctx, `UPDATE email_verifications SET used_at = now() WHERE user_id = $1 AND used_at IS NULL`, u.ID); err != nil {
			return err
		}
		return markVerified(ctx, tx, &u)
	})
	return u, err
}

// markVerified confirms u's address in tx. The first time, u also joins every workspace
// that invited that address: the invitations were waiting for that proof.
func markVerified(ctx context.Context, tx pgx.Tx, u *User) error {
	tag, err := tx.Exec(ctx, `UPDATE users SET email_verified = true WHERE id = $1 AND NOT email_verified`, u.ID)
	if err != nil {
		return err
	}
	u.EmailVerified = true
	if tag.RowsAffected() == 0 {
		return nil
	}
	return acceptInvitationsTx(ctx, tx, *u)
}

// handleVerifyEmail takes {"token"} (or the link) and confirms its account's address.
func (s *server) handleVerifyEmail(w http.ResponseWriter, r *http.Request) {
	var req struct{ Token string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	u, err := s.confirmEmail(r.Context(), req.Token)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.auditAs(r, u, "", "account.email_verified", u.Email, http.StatusOK, nil)
	writeJSON(w, http.StatusOK, u)
}

// handleResendVerification emails the signed-in user a new confirmation link.
func (s *server) handleResendVerification(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	if p.User.EmailVerified {
		writeErr(w, conflictf("%s is already confirmed", p.User.Email))
		return
	}
	if err := s.sendVerification(r.Context(), p.User); err != nil {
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

// pageVerify shows a confirmation link's page, with the button that confirms.
func (s *server) pageVerify(w http.ResponseWriter, r *http.Request) {
	render(w, verifyPage, map[string]any{"Title": "Confirm your email", "Token": r.PathValue("token")})
}

// actionVerify confirms the address a confirmation link was sent to.
func (s *server) actionVerify(w http.ResponseWriter, r *http.Request) {
	u, err := s.confirmEmail(r.Context(), r.PathValue("token"))
	if err != nil {
		pageErr(w, err)
		return
	}
	s.auditAs(r, u, "", "account.email_verified", u.Email, http.StatusOK, nil)
	render(w, verifyPage, map[string]any{"Title": "Email confirmed", "Done": u.Email})
}

// actionResendVerification emails the signed-in user a new confirmation link, and goes
// back to the page they asked from.
func (s *server) actionResendVerification(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	err := s.sendVerification(r.Context(), p.User)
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
