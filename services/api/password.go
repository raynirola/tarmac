// Password resets. Asking for one always looks the same, whether or not the email has an
// account, so it can't be used to find out who's signed up. A reset link (tmr_...) works
// once, for an hour; using it sets the new password, confirms the email (the link went
// there), and signs the account out everywhere: every dashboard session ends and every
// API token is revoked, so whoever else held the account loses it.

package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Password reset settings: how long a link works, how many an account gets an hour,
// and what links and tokens look like.
const (
	resetLifetime  = time.Hour
	resetsPerHour  = 3 // per mailbox (mailboxKey); more requests are quietly dropped
	resetLinkPath  = "/reset/"
	resetTokenPref = "tmr_"
)

// requestReset emails a reset link if the address has an account, within the limits on
// reset emails (mail_limits.go), asked for from ip. It never says which: a client over
// its limit is refused whether or not the address has an account, and an account over
// its own gets nothing, quietly.
func (s *server) requestReset(ctx context.Context, ip, email string) error {
	email = strings.ToLower(strings.TrimSpace(email))
	if !s.otherMails.take(clientKey(ip)) {
		return errMailIPThrottled
	}
	var userID string
	err := s.db.QueryRow(ctx, `SELECT id FROM users WHERE email = $1`, email).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	token, hash := newSecret(resetTokenPref)
	if recorded, err := s.recordReset(ctx, userID, mailboxKey(email), hash); err != nil || !recorded {
		return err
	}
	subject, body := resetEmail(s.dashboardURL + resetLinkPath + token)
	s.mail.sendAsync(email, subject, body)
	return nil
}

// resetUser is who a still-valid reset token belongs to.
func (s *server) resetUser(ctx context.Context, token string) (User, error) {
	var u User
	err := s.db.QueryRow(ctx,
		`SELECT `+userColumnsU+` FROM password_resets r JOIN users u ON u.id = r.user_id
		 WHERE r.token_hash = $1 AND r.used_at IS NULL AND r.expires_at > now()`, hashSecret(token)).Scan(scanUser(&u)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return u, notFoundf("that reset link doesn't exist, was used, or expired; ask for a new one")
	}
	return u, err
}

// resetPassword uses a reset token: it sets the password, retires every outstanding
// reset link for the account, confirms its email, ends all its dashboard sessions,
// revokes all its API tokens and marks its GitHub sign-in links unconfirmed
// (github_identities.go). For an account whose address wasn't confirmed, recovered
// says it was recovered (recoverAccount): taken from whoever made it, along with the
// workspaces it was in, which are stopped if that suspended them.
func (s *server) resetPassword(ctx context.Context, token, password string) (u User, recovered bool, err error) {
	if len(password) < minPasswordLen {
		return User{}, false, badRequestf("passwords are at least %d characters", minPasswordLen)
	}
	// The link is checked, and attempts on its account limited, before hashing.
	if u, err = s.resetUser(ctx, token); err != nil {
		return User{}, false, err
	}
	if err := s.authLimits.account(u.ID); err != nil {
		return User{}, false, err
	}
	hash, err := hashPassword(ctx, password)
	if err != nil {
		return User{}, false, err
	}
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx,
			`UPDATE password_resets r SET used_at = now() FROM users u
			 WHERE r.token_hash = $1 AND r.used_at IS NULL AND r.expires_at > now() AND u.id = r.user_id
			 RETURNING `+userColumnsU, hashSecret(token)).Scan(scanUser(&u)...)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFoundf("that reset link doesn't exist, was used, or expired; ask for a new one")
		}
		if err != nil {
			return err
		}
		if !u.EmailVerified {
			// Resetting proves the address, as confirming it does: for an account whose
			// address was never confirmed, whoever made it may not be its owner, so it's
			// recovered (recoverAccount), not just given a new password.
			if err := recoverAccount(ctx, tx, &u, string(hash)); err != nil {
				return err
			}
			recovered = true
			return markVerified(ctx, tx, &u)
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET password_hash = $2 WHERE id = $1`, u.ID, string(hash)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE password_resets SET used_at = now() WHERE user_id = $1 AND used_at IS NULL`, u.ID); err != nil {
			return err
		}
		if err := markVerified(ctx, tx, &u); err != nil {
			return err
		}
		// A GitHub account linked by whoever had the account is a way back in, like a
		// token: each link needs the new password, or GitHub vouching for the account's
		// email, before it signs in again.
		if err := unconfirmIdentities(ctx, tx, u.ID); err != nil {
			return err
		}
		u.Epoch, err = signOutEverywhere(ctx, tx, u.ID, "", "")
		return err
	})
	if err != nil {
		return u, false, err
	}
	s.revoked(u.ID)
	if recovered {
		go s.stopSuspendedWorkspaces()
	}
	return u, recovered, nil
}

// handleForgotPassword takes {"email"} and always answers 202.
func (s *server) handleForgotPassword(w http.ResponseWriter, r *http.Request) {
	var req struct{ Email string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if err := s.requestReset(r.Context(), clientIP(r), req.Email); err != nil {
		writeErr(w, err)
		return
	}
	s.auditAs(r, User{Email: strings.ToLower(strings.TrimSpace(req.Email))}, "", "account.password_reset_request", "", http.StatusAccepted, nil)
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "if that email has an account, a reset link is on its way"})
}

// resetResult is what a password reset answers: whether it recovered the account
// (resetPassword), which left the workspaces it was in.
type resetResult struct {
	Recovered bool `json:"recovered"`
}

// handleResetPassword takes {"token", "password"}.
func (s *server) handleResetPassword(w http.ResponseWriter, r *http.Request) {
	var req struct{ Token, Password string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	u, recovered, err := s.resetPassword(r.Context(), resetToken(req.Token), req.Password)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.auditAs(r, u, "", "account.password_reset", u.Email, http.StatusOK, resetDetails(recovered))
	writeJSON(w, http.StatusOK, resetResult{Recovered: recovered})
}

// resetDetails is a password reset's audit details: {"recovered": true} when it
// recovered the account.
func resetDetails(recovered bool) map[string]any {
	if !recovered {
		return nil
	}
	return map[string]any{"recovered": true}
}

// resetToken accepts a token or the whole link.
func resetToken(s string) string {
	if i := strings.LastIndex(s, resetLinkPath); i >= 0 {
		return s[i+len(resetLinkPath):]
	}
	return strings.TrimSpace(s)
}
