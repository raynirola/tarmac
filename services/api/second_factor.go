// Two-factor authentication. Every account signs in with two factors: a password or
// GitHub, then an authenticator app's code (totp.go), a passkey (passkeys.go) or a
// recovery code (recovery_codes.go). A passkey alone, with its user verification, is
// both. Until the second factor is presented a sign-in stays pending (pending_signin.go);
// an account with no factor yet enrolls one first, once it proved it has its confirmed
// email address in that sign-in (email_codes.go), and gets its recovery codes.
//
// Changing what protects an account (adding or removing a factor, new recovery codes,
// the password, making API tokens) takes a recent sign-in: both factors proved within
// recentSignIn, on the session or token at hand. The last factor can't be removed, and
// removing one signs the account out everywhere else. Operators who signed in recently
// can remove every factor of an account that lost them all (handleResetSecondFactor),
// which then enrolls again. The owner is emailed of every factor added or removed,
// recovery code used, operator reset and run of wrong codes (mail_account.go).
//
// Second-factor attempts are limited per account and per client (authLimits), per
// pending sign-in, and by the account's own count of wrong codes, kept in the database
// (second_factor_lockout.go); failures are audited in summary (auditFailureNow).

package main

import (
	"context"
	"crypto/hmac"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// recentSignIn is how long after proving both factors a session or token may change
// what protects the account.
const recentSignIn = 10 * time.Minute

// errNeedRecentSignIn refuses a change that takes a recent sign-in.
var errNeedRecentSignIn = &apiError{http.StatusForbidden, "this needs a recent sign-in: sign in again (tarmac login; with a passkey, tarmac login --browser), then retry within 10 minutes, or make the change in the dashboard"}

// needRecent fails unless the caller signed in with both factors within recentSignIn
// of now.
func needRecent(p principal, now time.Time) error {
	if p.VerifiedAt.IsZero() || now.Sub(p.VerifiedAt) > recentSignIn || p.VerifiedAt.After(now.Add(time.Minute)) {
		return errNeedRecentSignIn
	}
	return nil
}

// errBadCode is the one answer to a wrong, stale or reused code.
var errBadCode = &apiError{http.StatusUnauthorized, "that code isn't right; try the newest one from your app, or a recovery code"}

// errLastFactor refuses removing an account's last factor.
var errLastFactor = conflictf("add another authenticator app or passkey before removing this one")

// totpDevice is an authenticator app as its owner sees it: never its secret.
type totpDevice struct {
	ID         string
	Name       string
	CreatedAt  time.Time
	LastUsedAt *time.Time
}

// passkeyInfo is a passkey as its owner sees it: its name, the host it works on and
// when it was made and last used.
type passkeyInfo struct {
	ID         string
	Name       string
	RPID       string
	CreatedAt  time.Time
	LastUsedAt *time.Time
}

// factors are an account's second factors: its confirmed authenticator apps, its
// passkeys, and how many unused recovery codes it has.
type factors struct {
	TOTP         []totpDevice
	Passkeys     []passkeyInfo
	RecoveryLeft int
}

// count is how many factors there are, recovery codes aside.
func (f factors) count() int { return len(f.TOTP) + len(f.Passkeys) }

// methods are the ways a pending API sign-in can be finished: totp and recovery take a
// code; passkey needs the browser (tarmac login --browser).
func (f factors) methods() []string {
	var m []string
	if len(f.TOTP) > 0 {
		m = append(m, "totp")
	}
	if len(f.Passkeys) > 0 {
		m = append(m, "passkey")
	}
	if f.RecoveryLeft > 0 {
		m = append(m, "recovery")
	}
	return m
}

// mayRemove refuses removing a factor when it's the last one.
func mayRemove(f factors) error {
	if f.count() <= 1 {
		return errLastFactor
	}
	return nil
}

// factorsOf lists user userID's second factors.
func (s *server) factorsOf(ctx context.Context, userID string) (factors, error) {
	var f factors
	rows, err := s.db.Query(ctx, `SELECT id, name, created_at, last_used_at FROM totp_devices
		WHERE user_id = $1 AND confirmed_at IS NOT NULL ORDER BY created_at`, userID)
	if err != nil {
		return f, err
	}
	if f.TOTP, err = pgx.CollectRows(rows, pgx.RowToStructByPos[totpDevice]); err != nil {
		return f, err
	}
	rows, err = s.db.Query(ctx, `SELECT id, name, rp_id, created_at, last_used_at FROM passkeys WHERE user_id = $1 ORDER BY created_at`, userID)
	if err != nil {
		return f, err
	}
	if f.Passkeys, err = pgx.CollectRows(rows, pgx.RowToStructByPos[passkeyInfo]); err != nil {
		return f, err
	}
	f.RecoveryLeft, err = s.recoveryCodesLeft(ctx, userID)
	return f, err
}

// hasFactorSQL says whether account $1 has a second factor: a confirmed authenticator
// app or a passkey.
const hasFactorSQL = `SELECT EXISTS (SELECT 1 FROM totp_devices WHERE user_id = $1 AND confirmed_at IS NOT NULL)
	OR EXISTS (SELECT 1 FROM passkeys WHERE user_id = $1)`

// hasFactor reports whether user userID has enrolled a second factor.
func (s *server) hasFactor(ctx context.Context, userID string) (bool, error) {
	var has bool
	err := s.db.QueryRow(ctx, hasFactorSQL, userID).Scan(&has)
	return has, err
}

// factorName is a factor's name as its owner gave it (trimmed, at most 60 characters),
// or fallback.
func factorName(name, fallback string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return fallback
	}
	if len(name) > 60 {
		name = name[:60]
	}
	return name
}

// startTOTP makes a new, unconfirmed authenticator app for u, named name, and returns
// its ID and secret, to show once. Setups left unconfirmed for a day are dropped.
func (s *server) startTOTP(ctx context.Context, u User, name string) (string, []byte, error) {
	secret := newTOTPSecret()
	id, err := s.addTOTPDevice(ctx, u, name, secret)
	return id, secret, err
}

// addTOTPDevice stores an unconfirmed authenticator app for u with the given secret,
// named name, and returns its ID. Setups left unconfirmed for a day are dropped first.
func (s *server) addTOTPDevice(ctx context.Context, u User, name string, secret []byte) (string, error) {
	sealed, err := s.keys.sealUser(ctx, u.ID, kindTOTP, secret)
	if err != nil {
		return "", err
	}
	if _, err := s.db.Exec(ctx, `DELETE FROM totp_devices WHERE user_id = $1 AND confirmed_at IS NULL AND created_at < now() - interval '1 day'`, u.ID); err != nil {
		return "", err
	}
	id := "otp_" + newID()
	_, err = s.db.Exec(ctx, `INSERT INTO totp_devices (id, user_id, name, secret) VALUES ($1, $2, $3, $4)`,
		id, u.ID, factorName(name, "Authenticator app"), sealed)
	return id, err
}

// pendingTOTPSecret is the secret of u's unconfirmed authenticator app id, to show its
// setup again after a wrong code.
func (s *server) pendingTOTPSecret(ctx context.Context, u User, id string) ([]byte, error) {
	var sealed string
	err := s.db.QueryRow(ctx, `SELECT secret FROM totp_devices WHERE id = $1 AND user_id = $2 AND confirmed_at IS NULL`, id, u.ID).Scan(&sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFoundf("that setup expired; start again")
	}
	if err != nil {
		return nil, err
	}
	return s.keys.openUser(ctx, u.ID, kindTOTP, sealed)
}

// confirmTOTP confirms u's unconfirmed authenticator app id with a code from it, which
// then counts as used, and emails the owner. enrolling is the pending sign-in enrolling
// the account's first factor, or nil from the account page (mayAddFactor). If it's the
// account's first enrollment, it also makes the account's recovery codes, returned to
// show once (otherwise codes is nil).
func (s *server) confirmTOTP(ctx context.Context, u User, id, code string, enrolling *pendingSignIn) (codes []string, err error) {
	secret, err := s.pendingTOTPSecret(ctx, u, id)
	if err != nil {
		return nil, err
	}
	step, ok := totpMatch(secret, code, time.Now(), 0)
	if !ok {
		return nil, errBadCode
	}
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if err := mayAddFactor(ctx, tx, u, enrolling); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE totp_devices SET confirmed_at = now(), last_step = $3, last_used_at = now()
			WHERE id = $1 AND user_id = $2 AND confirmed_at IS NULL`, id, u.ID, step)
		if err == nil && tag.RowsAffected() == 0 {
			return notFoundf("that setup expired; start again")
		}
		if err != nil {
			return err
		}
		codes, err = firstRecoveryCodes(ctx, tx, u.ID)
		return err
	})
	if err == nil {
		s.notifyAccount(u, addedNotice(enrolling))
	}
	return codes, err
}

// addedNotice is the notice of a factor added: the first, while enrolling, or another.
func addedNotice(enrolling *pendingSignIn) accountNotice {
	if enrolling != nil {
		return noticeFirstFactorAdded
	}
	return noticeFactorAdded
}

// mayAddFactor checks, in tx, that a factor may be added to u now, locking u's row until
// tx ends so two additions can't both pass for a first factor: u must still be at the
// credentials epoch it was read at (errCredentialsChanged). For a first factor,
// enrolling (its pending sign-in) must still be there (errChallengeGone), have proved
// the account's address (errProveEmailFirst), and the account must still have no factor
// (errAlreadyEnabled).
func mayAddFactor(ctx context.Context, tx querier, u User, enrolling *pendingSignIn) error {
	tag, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 AND credentials_epoch = $2 FOR UPDATE`, u.ID, u.Epoch)
	if err := credentialWritten(tag, err); err != nil || enrolling == nil {
		return err
	}
	var proved bool
	err = tx.QueryRow(ctx, `SELECT email_proved FROM pending_sign_ins WHERE token_hash = $1 AND user_id = $2 AND expires_at > now()`,
		enrolling.Hash, u.ID).Scan(&proved)
	if errors.Is(err, pgx.ErrNoRows) {
		return errChallengeGone
	}
	if err != nil {
		return err
	}
	if !proved {
		return errProveEmailFirst
	}
	var has bool
	if err := tx.QueryRow(ctx, hasFactorSQL, u.ID).Scan(&has); err != nil {
		return err
	}
	if has {
		return errAlreadyEnabled
	}
	return nil
}

// firstRecoveryCodes makes user userID's recovery codes, in tx, if it never had any:
// at its first enrollment. Otherwise it returns nil.
func firstRecoveryCodes(ctx context.Context, tx querier, userID string) ([]string, error) {
	var any bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM recovery_codes WHERE user_id = $1)`, userID).Scan(&any); err != nil || any {
		return nil, err
	}
	return replaceRecoveryCodes(ctx, tx, userID)
}

// checkTOTP checks code against user userID's authenticator apps at now, using it up on
// the one it's from. It reports that device's name, or ok false for a wrong, stale or
// reused code.
func (s *server) checkTOTP(ctx context.Context, userID, code string, now time.Time) (name string, ok bool, err error) {
	devices, err := s.confirmedTOTPDevices(ctx, userID)
	if err != nil {
		return "", false, err
	}
	for _, d := range devices {
		secret, err := s.keys.openUser(ctx, userID, kindTOTP, d.Secret)
		if err != nil {
			return "", false, err
		}
		step, match := totpMatch(secret, code, now, d.LastStep)
		if !match {
			continue
		}
		// Only one request may use a step: the update fails for a racing second.
		tag, err := s.db.Exec(ctx, `UPDATE totp_devices SET last_step = $2, last_used_at = now() WHERE id = $1 AND last_step < $2`, d.ID, step)
		return d.Name, err == nil && tag.RowsAffected() == 1, err
	}
	return "", false, nil
}

// sealedTOTPDevice is a confirmed authenticator app as stored: its secret still sealed,
// and the last step a code was used for.
type sealedTOTPDevice struct {
	ID, Name, Secret string
	LastStep         int64
}

// confirmedTOTPDevices lists user userID's confirmed authenticator apps, as stored.
func (s *server) confirmedTOTPDevices(ctx context.Context, userID string) ([]sealedTOTPDevice, error) {
	rows, err := s.db.Query(ctx, `SELECT id, name, secret, last_step FROM totp_devices WHERE user_id = $1 AND confirmed_at IS NOT NULL`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[sealedTOTPDevice])
}

// hasTOTPSecret reports whether one of user userID's confirmed authenticator apps has
// secret, without using up a code.
func (s *server) hasTOTPSecret(ctx context.Context, userID string, secret []byte) (bool, error) {
	devices, err := s.confirmedTOTPDevices(ctx, userID)
	if err != nil {
		return false, err
	}
	for _, d := range devices {
		have, err := s.keys.openUser(ctx, userID, kindTOTP, d.Secret)
		if err != nil {
			return false, err
		}
		if hmac.Equal(have, secret) {
			return true, nil
		}
	}
	return false, nil
}

// checkSecondFactor checks a code from user u, signing in from request r: an
// authenticator code, or else a recovery code, which is spent. Attempts are limited
// per account and client first, and refused while the account is locked after wrong
// codes (second_factor_lockout.go); a wrong code counts against the account, a right
// one clears its count. It returns which it was ("totp" or "recovery"), or errBadCode.
// A recovery code's use is audited, with how many are left, and its owner emailed.
func (s *server) checkSecondFactor(r *http.Request, u User, code string) (string, error) {
	ctx := r.Context()
	if err := s.authLimits.secondFactor(u.ID, clientIP(r)); err != nil {
		return "", err
	}
	if err := s.secondFactorLocked(ctx, u.ID); err != nil {
		return "", err
	}
	method, err := s.matchSecondFactor(ctx, u.ID, code)
	if err == errBadCode {
		s.failedCode(r, u)
	}
	if err == nil {
		err = s.clearFailedCodes(ctx, u.ID)
	}
	if err == nil && method == "recovery" {
		left, _ := s.recoveryCodesLeft(ctx, u.ID)
		s.auditAs(r, u, "", "account.recovery_code_used", u.Email, http.StatusOK, map[string]any{"left": left})
		s.notifyAccount(u, noticeRecoveryUsed)
	}
	return method, err
}

// matchSecondFactor checks code against user userID's authenticator apps if it looks
// like one of their codes, and against its recovery codes otherwise (spending the one
// it matches). It returns which it was, and errBadCode if it matched nothing.
func (s *server) matchSecondFactor(ctx context.Context, userID, code string) (string, error) {
	if isTOTPCode(code) {
		_, ok, err := s.checkTOTP(ctx, userID, code, time.Now())
		return "totp", codeOutcome(ok, err)
	}
	ok, err := s.useRecoveryCode(ctx, userID, code)
	return "recovery", codeOutcome(ok, err)
}

// codeOutcome is a code check's error: err, else errBadCode unless the code matched.
func codeOutcome(ok bool, err error) error {
	if err == nil && !ok {
		return errBadCode
	}
	return err
}

// removeFactor removes u's authenticator app or passkey (kind "totp" or "passkey") id,
// unless it's the last factor, and signs the account out everywhere but keepSession (a
// session's secret): whoever had the factor may hold a session made with it.
func (s *server) removeFactor(ctx context.Context, u User, kind, id, keepSession string) error {
	table := map[string]string{"totp": "totp_devices", "passkey": "passkeys"}[kind]
	if table == "" {
		return notFoundf("no such factor")
	}
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		// The account's row, locked, so two removals can't each leave the other's last.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, u.ID); err != nil {
			return err
		}
		var f factors
		var apps, keys int
		if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM totp_devices WHERE user_id = $1 AND confirmed_at IS NOT NULL),
			(SELECT count(*) FROM passkeys WHERE user_id = $1)`, u.ID).Scan(&apps, &keys); err != nil {
			return err
		}
		f.TOTP, f.Passkeys = make([]totpDevice, apps), make([]passkeyInfo, keys)
		if err := mayRemove(f); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE id = $1 AND user_id = $2`, id, u.ID)
		if err == nil && tag.RowsAffected() == 0 {
			return notFoundf("you have no such %s", map[string]string{"totp": "authenticator app", "passkey": "passkey"}[kind])
		}
		if err != nil {
			return err
		}
		_, err = signOutEverywhere(ctx, tx, u.ID, keepSession, "")
		return err
	})
	if err == nil {
		s.revoked(u.ID)
		s.notifyAccount(u, noticeFactorRemoved)
	}
	return err
}

// deleteFactors removes every second factor and recovery code of user userID, in db,
// and clears its count of wrong codes: for an account recovered from whoever made it,
// or reset by an operator. It enrolls afresh at its next sign-in.
func deleteFactors(ctx context.Context, db querier, userID string) error {
	for _, table := range []string{"totp_devices", "passkeys", "recovery_codes"} {
		if _, err := db.Exec(ctx, `DELETE FROM `+table+` WHERE user_id = $1`, userID); err != nil {
			return err
		}
	}
	_, err := db.Exec(ctx, `UPDATE users SET second_factor_failures = 0, second_factor_locked_until = NULL WHERE id = $1`, userID)
	return err
}

// resetSecondFactor removes every factor and recovery code of the account with email,
// for an operator, signs it out everywhere and emails its owner. Its owner enrolls
// again at the next sign-in, once it proved its address again (email_codes.go), so the
// reset doesn't leave the account to whoever has its password.
func (s *server) resetSecondFactor(ctx context.Context, email string) (User, error) {
	var u User
	email = strings.ToLower(strings.TrimSpace(email))
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT `+userColumns+` FROM users WHERE email = $1 FOR UPDATE`, email).Scan(scanUser(&u)...)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFoundf("no account has the email %s", email)
		}
		if err != nil {
			return err
		}
		if err := deleteFactors(ctx, tx, u.ID); err != nil {
			return err
		}
		_, err = signOutEverywhere(ctx, tx, u.ID, "", "")
		return err
	})
	if err == nil {
		s.revoked(u.ID)
		s.notifyAccount(u, noticeOperatorReset)
	}
	return u, err
}

// handleResetSecondFactor takes {"email"}, for an operator who signed in recently
// (needRecent): it removes every second factor and recovery code of that account
// (resetSecondFactor).
func (s *server) handleResetSecondFactor(w http.ResponseWriter, r *http.Request) {
	var req struct{ Email string }
	p, _ := principalFrom(r.Context())
	err := s.needOperator(r.Context())
	if err == nil {
		err = needRecent(p, time.Now())
	}
	if err == nil {
		err = decodeJSON(r, &req)
	}
	var u User
	if err == nil {
		u, err = s.resetSecondFactor(r.Context(), req.Email)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	auditNote(r.Context(), "account", u.Email)
	writeJSON(w, http.StatusOK, map[string]string{"status": "removed every second factor of " + u.Email +
		"; they were emailed, and set up a new one at their next sign-in, with a code we email them"})
}
