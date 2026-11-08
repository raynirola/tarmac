// The account page's "Two-factor authentication" section: adding and removing
// authenticator apps (passkeys are in dashboard_passkeys.go), new recovery codes, and
// the check that every change to it takes (needRecentPage, actionConfirmIdentity).

package main

import (
	"net/http"
	"net/url"
	"time"
)

// needRecentPage checks that the request signed in recently (needRecent); if not, it
// sends the browser to confirm it's them first, coming back to the account page, and
// reports false.
func (s *server) needRecentPage(w http.ResponseWriter, r *http.Request) bool {
	return s.needRecentPageTo(w, r, "/account#2fa")
}

// needRecentPageTo is needRecentPage, coming back to next.
func (s *server) needRecentPageTo(w http.ResponseWriter, r *http.Request, next string) bool {
	p, _ := principalFrom(r.Context())
	if needRecent(p, time.Now()) == nil {
		return true
	}
	http.Redirect(w, r, "/account/confirm?"+url.Values{"next": {next}}.Encode(), http.StatusSeeOther)
	return false
}

// actionAddTOTP starts setting up another authenticator app from the account page, and
// shows its QR code and secret.
func (s *server) actionAddTOTP(w http.ResponseWriter, r *http.Request) {
	if !s.needRecentPage(w, r) {
		return
	}
	p, _ := principalFrom(r.Context())
	id, secret, err := s.startTOTP(r.Context(), p.User, r.FormValue("name"))
	if err != nil {
		pageErr(w, err)
		return
	}
	s.renderAccount(w, r, map[string]any{"TOTPSetup": totpSetupData(id, secret, p.User.Email)})
}

// actionConfirmTOTP confirms the authenticator app being set up from the account page
// with a code from it. A wrong code shows its setup again.
func (s *server) actionConfirmTOTP(w http.ResponseWriter, r *http.Request) {
	if !s.needRecentPage(w, r) {
		return
	}
	p, _ := principalFrom(r.Context())
	id := r.FormValue("device")
	err := s.authLimits.secondFactor(p.User.ID, clientIP(r))
	var codes []string
	if err == nil {
		codes, err = s.confirmTOTP(r.Context(), p.User, id, r.FormValue("code"), nil)
	}
	if err != nil {
		secret, serr := s.pendingTOTPSecret(r.Context(), p.User, id)
		if serr != nil {
			done(w, r, "/account#2fa", serr, "")
			return
		}
		w.WriteHeader(errStatus(err))
		s.renderAccount(w, r, map[string]any{"TOTPSetup": totpSetupData(id, secret, p.User.Email), "TOTPErr": userMessage(err)})
		return
	}
	auditNote(r.Context(), "factor", "totp")
	if codes != nil {
		s.renderAccount(w, r, map[string]any{"NewCodes": codes})
		return
	}
	done(w, r, "/account#2fa", nil, "Authenticator app added.")
}

// actionRemoveFactor removes one of the account's authenticator apps or passkeys (kind
// "totp" or "passkey"), unless it's the last factor; the account is signed out
// everywhere else.
func (s *server) actionRemoveFactor(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.needRecentPage(w, r) {
			return
		}
		p, _ := principalFrom(r.Context())
		err := s.removeFactor(r.Context(), p.User, kind, r.PathValue("id"), requestSession(r))
		auditNote(r.Context(), "factor", kind)
		done(w, r, "/account#2fa", err, "Removed. You're signed out everywhere else.")
	}
}

// actionRegenerateCodes replaces the account's recovery codes and shows the new ones.
func (s *server) actionRegenerateCodes(w http.ResponseWriter, r *http.Request) {
	if !s.needRecentPage(w, r) {
		return
	}
	p, _ := principalFrom(r.Context())
	codes, err := s.regenerateRecoveryCodes(r.Context(), p.User.ID)
	if err != nil {
		pageErr(w, err)
		return
	}
	s.renderAccount(w, r, map[string]any{"NewCodes": codes})
}

// pageConfirmIdentity asks the signed-in user to prove both factors again before a
// change that takes a recent sign-in: their password and a code, or a passkey.
func (s *server) pageConfirmIdentity(w http.ResponseWriter, r *http.Request) {
	s.renderConfirmIdentity(w, r, "")
}

// renderConfirmIdentity draws the confirmation page, with errMsg from the last try.
func (s *server) renderConfirmIdentity(w http.ResponseWriter, r *http.Request, errMsg string) {
	p, _ := principalFrom(r.Context())
	has, err := s.hasPassword(r.Context(), p.User.ID)
	if err != nil {
		pageErr(w, err)
		return
	}
	_, _, passkeysHere := webauthnRP(s.dashboardURL, r)
	render(w, confirmPage, map[string]any{"Title": "Confirm it's you", "Email": p.User.Email, "Next": safeNext(r.FormValue("next")),
		"HasPassword": has, "PasskeysHere": passkeysHere, "Err": errMsg})
}

// actionConfirmIdentity checks the password and a code (an authenticator's or a
// recovery code) and, if both are right, counts the session as signed in just now.
func (s *server) actionConfirmIdentity(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	err := s.checkPassword(r, p.User, r.FormValue("password"))
	if err == nil {
		_, err = s.checkSecondFactor(r, p.User, r.FormValue("code"))
	}
	if err == nil {
		_, err = s.db.Exec(r.Context(), `UPDATE sessions SET verified_at = now() WHERE token_hash = $1`, p.Session)
	}
	if err != nil {
		w.WriteHeader(errStatus(err))
		s.renderConfirmIdentity(w, r, userMessage(err))
		return
	}
	http.Redirect(w, r, safeNext(r.FormValue("next")), http.StatusSeeOther)
}

// errNoPassword refuses confirming with a password for an account that has none.
var errNoPassword = badRequestf("this account has no password: use a passkey, or sign out and sign in again")

// errWrongPassword is the answer to a wrong password when confirming it's you.
var errWrongPassword = &apiError{http.StatusUnauthorized, "that password isn't right"}

// checkPassword checks u's password, limited per account before it's hashed.
func (s *server) checkPassword(r *http.Request, u User, password string) error {
	if err := s.authLimits.account(u.ID); err != nil {
		return err
	}
	var hash string
	if err := s.db.QueryRow(r.Context(), `SELECT COALESCE(password_hash, '') FROM users WHERE id = $1`, u.ID).Scan(&hash); err != nil {
		return err
	}
	if hash == "" {
		return errNoPassword
	}
	match, err := passwordMatches(r.Context(), hash, password)
	if err == nil && !match {
		err = errWrongPassword
	}
	return err
}
