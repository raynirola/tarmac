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
	"golang.org/x/crypto/bcrypt"
)

// Password reset settings: how long a link works, how many an account gets an hour,
// and what links and tokens look like.
const (
	resetLifetime  = time.Hour
	resetsPerHour  = 3 // per account; more requests are quietly dropped
	resetLinkPath  = "/reset/"
	resetTokenPref = "tmr_"
)

// requestReset emails a reset link if the address has an account. It never says which.
func (s *server) requestReset(ctx context.Context, email string) error {
	email = strings.ToLower(strings.TrimSpace(email))
	var userID string
	var recent int
	err := s.db.QueryRow(ctx,
		`SELECT u.id, (SELECT count(*) FROM password_resets r WHERE r.user_id = u.id AND r.created_at > now() - interval '1 hour')
		 FROM users u WHERE u.email = $1`, email).Scan(&userID, &recent)
	if errors.Is(err, pgx.ErrNoRows) || recent >= resetsPerHour {
		return nil
	}
	if err != nil {
		return err
	}
	token, hash := newSecret(resetTokenPref)
	if _, err := s.db.Exec(ctx, `INSERT INTO password_resets (token_hash, user_id, expires_at) VALUES ($1, $2, $3)`,
		hash, userID, time.Now().Add(resetLifetime)); err != nil {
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
// reset link for the account, confirms its email, ends all its dashboard sessions and
// revokes all its API tokens.
func (s *server) resetPassword(ctx context.Context, token, password string) (User, error) {
	if len(password) < minPasswordLen {
		return User{}, badRequestf("passwords are at least %d characters", minPasswordLen)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), 12)
	if err != nil {
		return User{}, err
	}
	var u User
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
		if _, err := tx.Exec(ctx, `UPDATE users SET password_hash = $2 WHERE id = $1`, u.ID, string(hash)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE password_resets SET used_at = now() WHERE user_id = $1 AND used_at IS NULL`, u.ID); err != nil {
			return err
		}
		if err := markVerified(ctx, tx, &u); err != nil {
			return err
		}
		return signOutEverywhere(ctx, tx, u.ID, "", "")
	})
	return u, err
}

// signOutEverywhere ends a user's dashboard sessions and revokes their API tokens, all
// but keepSession (a session's secret) and keepToken (a token's ID), when given.
func signOutEverywhere(ctx context.Context, tx pgx.Tx, userID, keepSession, keepToken string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1 AND token_hash <> $2`, userID, keepHash(keepSession)); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM api_tokens WHERE user_id = $1 AND id <> $2`, userID, keepToken)
	return err
}

// keepHash is the stored hash of a session to keep, or "" (which no session has) to
// keep none.
func keepHash(session string) string {
	if session == "" {
		return ""
	}
	return hashSecret(session)
}

// handleForgotPassword takes {"email"} and always answers 202.
func (s *server) handleForgotPassword(w http.ResponseWriter, r *http.Request) {
	var req struct{ Email string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if err := s.requestReset(r.Context(), req.Email); err != nil {
		writeErr(w, err)
		return
	}
	s.auditAs(r, User{Email: strings.ToLower(strings.TrimSpace(req.Email))}, "", "account.password_reset_request", "", http.StatusAccepted, nil)
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "if that email has an account, a reset link is on its way"})
}

// handleResetPassword takes {"token", "password"}.
func (s *server) handleResetPassword(w http.ResponseWriter, r *http.Request) {
	var req struct{ Token, Password string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	u, err := s.resetPassword(r.Context(), resetToken(req.Token), req.Password)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.auditAs(r, u, "", "account.password_reset", u.Email, http.StatusOK, nil)
	w.WriteHeader(http.StatusNoContent)
}

// resetToken accepts a token or the whole link.
func resetToken(s string) string {
	if i := strings.LastIndex(s, resetLinkPath); i >= 0 {
		return s[i+len(resetLinkPath):]
	}
	return strings.TrimSpace(s)
}
