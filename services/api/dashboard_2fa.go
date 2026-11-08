// The dashboard's two-factor pages: the second-factor page and enrollment, which a
// pending sign-in reaches (pending_signin.go); signing in with a passkey from the
// sign-in page; and the account page's "Two-factor authentication" section, with the
// check that a change to it takes (actionConfirmIdentity). Passkey ceremonies are JSON
// calls from web/static/passkey.js.

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5"
)

// dashboard2FARoutes registers the second-factor, enrollment, passkey and account
// two-factor pages and forms, the CLI approval page, and serves /assets/passkey.js.
func (s *server) dashboard2FARoutes(rt *router) {
	rt.HandleFunc("GET /assets/passkey.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		io.WriteString(w, passkeyJS)
	})
	rt.HandleFunc("GET /login/2fa", s.pageSecondFactor)
	rt.HandleFunc("POST /login/2fa", s.actionSecondFactor)
	rt.HandleFunc("POST /login/passkey/options", s.actionPasskeyLoginOptions)
	rt.HandleFunc("POST /login/passkey", s.actionPasskeyLogin)
	rt.HandleFunc("GET /login/enroll", s.pageEnroll)
	rt.HandleFunc("POST /login/enroll/totp", s.actionEnrollTOTP)
	rt.HandleFunc("POST /login/enroll/totp/confirm", s.actionEnrollTOTPConfirm)
	rt.HandleFunc("POST /login/enroll/passkey/options", s.actionPasskeyRegisterOptions)
	rt.HandleFunc("POST /login/enroll/passkey", s.actionPasskeyRegister)
	rt.HandleFunc("POST /login/enroll/codes", s.actionEnrollCodes)
	rt.HandleFunc("POST /login/finish", s.actionFinishSignIn)
	rt.HandleFunc("GET /account/confirm", s.pageConfirmIdentity)
	rt.HandleFunc("POST /account/confirm", s.actionConfirmIdentity)
	rt.HandleFunc("POST /account/2fa/totp", s.actionAddTOTP)
	rt.HandleFunc("POST /account/2fa/totp/confirm", s.actionConfirmTOTP)
	rt.HandleFunc("POST /account/2fa/totp/{id}/remove", s.actionRemoveFactor("totp"))
	rt.HandleFunc("POST /account/2fa/passkeys/options", s.actionPasskeyRegisterOptions)
	rt.HandleFunc("POST /account/2fa/passkeys", s.actionPasskeyRegister)
	rt.HandleFunc("POST /account/2fa/passkeys/{id}/remove", s.actionRemoveFactor("passkey"))
	rt.HandleFunc("POST /account/2fa/recovery", s.actionRegenerateCodes)
	rt.HandleFunc("GET /cli/approve", s.pageCLIApproval)
	rt.HandleFunc("POST /cli/approve", s.actionCLIApproval)
}

// --- the second-factor page

// pageSecondFactor asks a pending sign-in for its second factor: a code from an
// authenticator app, a passkey, or a recovery code. An account with no factor yet goes
// to enrollment instead, and one that just enrolled its first gets the button that
// finishes signing in.
func (s *server) pageSecondFactor(w http.ResponseWriter, r *http.Request) {
	p, err := s.pendingOf(r)
	if err != nil {
		pageErr(w, err)
		return
	}
	if p.Enrolled {
		render(w, enrollPage, map[string]any{"Title": "Save your recovery codes", "Email": p.User.Email, "Finish": true})
		return
	}
	s.renderSecondFactor(w, r, p, "")
}

// renderSecondFactor draws the second-factor page for p, with errMsg from the last try.
func (s *server) renderSecondFactor(w http.ResponseWriter, r *http.Request, p pendingSignIn, errMsg string) {
	f, err := s.factorsOf(r.Context(), p.User.ID)
	if err != nil {
		pageErr(w, err)
		return
	}
	if f.count() == 0 {
		http.Redirect(w, r, "/login/enroll", http.StatusSeeOther)
		return
	}
	_, _, passkeysHere := webauthnRP(s.dashboardURL, r)
	render(w, secondFactorPage, map[string]any{"Title": "Two-factor authentication", "Email": p.User.Email,
		"TOTP": len(f.TOTP) > 0, "Passkeys": len(f.Passkeys) > 0 && passkeysHere, "Next": p.Next, "Err": errMsg})
}

// actionSecondFactor checks the code a pending sign-in entered: from an authenticator
// app, or a recovery code. A right one signs the browser in; a wrong one counts against
// the sign-in, the account and the client, and too many end the sign-in.
func (s *server) actionSecondFactor(w http.ResponseWriter, r *http.Request) {
	p, err := s.pendingOf(r)
	if err != nil {
		pageErr(w, err)
		return
	}
	method, err := s.checkSecondFactor(r, p.User, r.FormValue("code"))
	if err == errBadCode {
		err = s.secondFactorFailed(r, p, method)
	}
	if err == errTooManyCodes {
		s.endPending(w, r)
		w.WriteHeader(http.StatusUnauthorized)
		render(w, loginPage, s.loginData(r, p.Next, p.User.Email, "Too many wrong codes. Sign in again."))
		return
	}
	if err != nil {
		w.WriteHeader(errStatus(err))
		s.renderSecondFactor(w, r, p, userMessage(err))
		return
	}
	s.completePending(w, r, p, method)
}

// completePending finishes pending sign-in p, its second factor (method) presented:
// it's used up, the browser gets a full session in its place, and goes on to where it
// was going.
func (s *server) completePending(w http.ResponseWriter, r *http.Request, p pendingSignIn, method string) {
	if err := s.takePending(r.Context(), p); err != nil {
		pageErr(w, err)
		return
	}
	clearCookie(w, r, pendingCookie, "/")
	if err := s.startSession(w, r, p.User); err != nil {
		pageErr(w, err)
		return
	}
	s.auditAs(r, p.User, "", "account.login", p.User.Email, http.StatusOK,
		map[string]any{"via": p.FirstFactor, "second_factor": method, "failed_codes": p.Failures})
	http.Redirect(w, r, safeNext(p.Next), http.StatusSeeOther)
}

// --- enrollment

// pageEnroll offers an account with no factor yet its choice of first one: an
// authenticator app or a passkey.
func (s *server) pageEnroll(w http.ResponseWriter, r *http.Request) {
	p, err := s.enrollingPending(r)
	if err != nil {
		s.enrollRefused(w, r, err)
		return
	}
	s.renderEnroll(w, r, p, nil)
}

// enrollingPending is the request's pending sign-in, if its account has no factor yet
// (errAlreadyEnabled otherwise): only such a one may enroll on the way in.
func (s *server) enrollingPending(r *http.Request) (pendingSignIn, error) {
	p, err := s.pendingOf(r)
	if err != nil {
		return p, err
	}
	has, err := s.hasFactor(r.Context(), p.User.ID)
	if err == nil && has {
		err = errAlreadyEnabled
	}
	return p, err
}

// enrollRefused answers an enrollment step that isn't for this sign-in: one whose
// account has a factor now goes to the second-factor page (which finishes a sign-in
// that just enrolled it).
func (s *server) enrollRefused(w http.ResponseWriter, r *http.Request, err error) {
	if err == errAlreadyEnabled {
		http.Redirect(w, r, "/login/2fa", http.StatusSeeOther)
		return
	}
	pageErr(w, err)
}

// renderEnroll draws the enrollment page for p, with data on top (an authenticator
// app being set up, an error).
func (s *server) renderEnroll(w http.ResponseWriter, r *http.Request, p pendingSignIn, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	_, _, passkeysHere := webauthnRP(s.dashboardURL, r)
	data["Title"], data["Email"], data["PasskeysHere"] = "Set up two-factor authentication", p.User.Email, passkeysHere
	render(w, enrollPage, data)
}

// totpSetupData is what the pages show of an authenticator app being set up: its ID,
// its secret as text, and its URI as a QR code.
func totpSetupData(id string, secret []byte, email string) map[string]any {
	return map[string]any{"ID": id, "Secret": totpEncoding.EncodeToString(secret), "QR": qrSVG(totpURI(secret, email))}
}

// actionEnrollTOTP starts setting up an authenticator app for an account with no factor
// yet, and shows its QR code and secret.
func (s *server) actionEnrollTOTP(w http.ResponseWriter, r *http.Request) {
	p, err := s.enrollingPending(r)
	if err == nil {
		err = s.authLimits.account(p.User.ID)
	}
	if err != nil {
		s.enrollRefused(w, r, err)
		return
	}
	id, secret, err := s.startTOTP(r.Context(), p.User, r.FormValue("name"))
	if err != nil {
		pageErr(w, err)
		return
	}
	s.renderEnroll(w, r, p, map[string]any{"Setup": totpSetupData(id, secret, p.User.Email)})
}

// actionEnrollTOTPConfirm confirms the authenticator app being set up with a code from
// it, and shows the account's new recovery codes, to save before going on.
func (s *server) actionEnrollTOTPConfirm(w http.ResponseWriter, r *http.Request) {
	p, err := s.enrollingPending(r)
	if err != nil {
		s.enrollRefused(w, r, err)
		return
	}
	id := r.FormValue("device")
	err = s.authLimits.secondFactor(p.User.ID, clientIP(r))
	var codes []string
	if err == nil {
		codes, err = s.confirmTOTP(r.Context(), p.User, id, r.FormValue("code"))
	}
	if err == errBadCode {
		err = s.secondFactorFailed(r, p, "totp")
	}
	if err != nil {
		s.enrollTOTPFailed(w, r, p, id, err)
		return
	}
	s.enrolled(w, r, p, "totp", codes)
}

// enrollTOTPFailed shows the authenticator app's setup again with why its code was
// refused, or ends the sign-in if it took too many.
func (s *server) enrollTOTPFailed(w http.ResponseWriter, r *http.Request, p pendingSignIn, id string, err error) {
	if err == errTooManyCodes {
		s.endPending(w, r)
		w.WriteHeader(http.StatusUnauthorized)
		render(w, loginPage, s.loginData(r, p.Next, p.User.Email, "Too many wrong codes. Sign in again."))
		return
	}
	secret, serr := s.pendingTOTPSecret(r.Context(), p.User, id)
	if serr != nil {
		pageErr(w, serr)
		return
	}
	w.WriteHeader(errStatus(err))
	s.renderEnroll(w, r, p, map[string]any{"Setup": totpSetupData(id, secret, p.User.Email), "Err": userMessage(err)})
}

// enrolled records that pending sign-in p enrolled its first factor (kind), audits it,
// and shows its recovery codes (codes; nil if they were shown already) with the button
// that finishes signing in.
func (s *server) enrolled(w http.ResponseWriter, r *http.Request, p pendingSignIn, kind string, codes []string) {
	if err := s.markEnrolled(r.Context(), p); err != nil {
		pageErr(w, err)
		return
	}
	s.auditAs(r, p.User, "", "account.2fa_enrolled", p.User.Email, http.StatusCreated, map[string]any{"factor": kind})
	render(w, enrollPage, map[string]any{"Title": "Save your recovery codes", "Email": p.User.Email, "Codes": codes, "Finish": true})
}

// actionEnrollCodes shows the recovery codes of an account that just enrolled a passkey
// as its first factor (the passkey's script posts here when it's done), making them if
// they weren't made yet.
func (s *server) actionEnrollCodes(w http.ResponseWriter, r *http.Request) {
	p, err := s.pendingOf(r)
	if err == nil && !p.Enrolled {
		err = errEnrollFirst
	}
	var codes []string
	if err == nil {
		err = pgx.BeginFunc(r.Context(), s.db, func(tx pgx.Tx) error {
			codes, err = firstRecoveryCodes(r.Context(), tx, p.User.ID)
			return err
		})
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	render(w, enrollPage, map[string]any{"Title": "Save your recovery codes", "Email": p.User.Email, "Codes": codes, "Finish": true})
}

// actionFinishSignIn finishes a pending sign-in that enrolled its first factor, once
// its recovery codes were shown: the browser gets a full session.
func (s *server) actionFinishSignIn(w http.ResponseWriter, r *http.Request) {
	p, err := s.pendingOf(r)
	if err == nil && !p.Enrolled {
		err = errEnrollFirst
	}
	if err != nil {
		pageErr(w, err)
		return
	}
	s.completePending(w, r, p, "enrolled")
}

// --- passkeys

// passkeyRequest is the browser's answer to a passkey ceremony: the ceremony it's for,
// the credential (WebAuthn's JSON), a new passkey's name, and where to go after.
type passkeyRequest struct {
	Ceremony   string          `json:"ceremony"`
	Credential json.RawMessage `json:"credential"`
	Name       string          `json:"name"`
	Next       string          `json:"next"`
}

// ceremonyOptions is what a ceremony's first request answers: its ID, and the options
// for navigator.credentials (WebAuthn's JSON: {"publicKey": ...}).
type ceremonyOptions struct {
	Ceremony string `json:"ceremony"`
	Options  any    `json:"options"`
}

// actionPasskeyLoginOptions starts signing in with a passkey, for anyone.
func (s *server) actionPasskeyLoginOptions(w http.ResponseWriter, r *http.Request) {
	rp, err := s.relyingParty(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	assertion, data, err := beginPasskeyLogin(rp)
	if err != nil {
		writeErr(w, err)
		return
	}
	id, err := s.ceremonies.put(ceremony{purpose: ceremonyLogin, rpID: rp.Config.RPID, data: *data}, time.Now())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ceremonyOptions{Ceremony: id, Options: assertion})
}

// actionPasskeyLogin finishes signing in with a passkey: both factors at once. The
// browser gets a full session in place of any session or pending sign-in it had, and
// is told where to go. A passkey that looks copied is refused, and audited.
func (s *server) actionPasskeyLogin(w http.ResponseWriter, r *http.Request) {
	var req passkeyRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	rp, err := s.relyingParty(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	data, err := s.ceremonies.take(req.Ceremony, ceremonyLogin, "", rp.Config.RPID, time.Now())
	if err != nil {
		writeErr(w, err)
		return
	}
	pu, cred, err := finishPasskeyLogin(rp, data, req.Credential, s.passkeyLookup(r.Context(), rp.Config.RPID))
	if err == errPasskeyCloned {
		s.auditAs(r, pu.user, "", "account.passkey_clone_suspected", pu.user.Email, http.StatusUnauthorized, nil)
	}
	if err == nil {
		err = s.recordPasskeyUse(r.Context(), cred)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	s.endPending(w, r)
	if token := requestSession(r); token != "" {
		s.db.Exec(r.Context(), `DELETE FROM sessions WHERE token_hash = $1`, hashSecret(token))
		s.revoked(pu.user.ID)
	}
	if err := s.startSession(w, r, pu.user); err != nil {
		writeErr(w, err)
		return
	}
	s.auditAs(r, pu.user, "", "account.login", pu.user.Email, http.StatusOK, map[string]any{"via": "passkey"})
	writeJSON(w, http.StatusOK, map[string]string{"redirect": safeNext(req.Next)})
}

// passkeyRegistrant is who may make a passkey on request r, and the check for it: a
// pending sign-in whose account has no factor yet (enrolling), or a full session that
// signed in recently (the account page).
func (s *server) passkeyRegistrant(r *http.Request) (User, *pendingSignIn, error) {
	pr, _ := principalFrom(r.Context())
	if pr.Pending {
		p, err := s.enrollingPending(r)
		return p.User, &p, err
	}
	return pr.User, nil, needRecent(pr, time.Now())
}

// actionPasskeyRegisterOptions starts making a passkey, while enrolling or from the
// account page.
func (s *server) actionPasskeyRegisterOptions(w http.ResponseWriter, r *http.Request) {
	u, _, err := s.passkeyRegistrant(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	rp, err := s.relyingParty(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	pu, err := s.passkeysFor(r.Context(), u, rp.Config.RPID)
	if err != nil {
		writeErr(w, err)
		return
	}
	creation, data, err := beginPasskeyRegistration(rp, pu)
	if err != nil {
		writeErr(w, err)
		return
	}
	id, err := s.ceremonies.put(ceremony{purpose: ceremonyRegister, userID: u.ID, rpID: rp.Config.RPID, data: *data}, time.Now())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ceremonyOptions{Ceremony: id, Options: creation})
}

// actionPasskeyRegister finishes making a passkey and stores it. While enrolling, the
// browser goes on to its recovery codes (the script posts /login/enroll/codes); from the
// account page, back to it.
func (s *server) actionPasskeyRegister(w http.ResponseWriter, r *http.Request) {
	var req passkeyRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	u, pending, err := s.passkeyRegistrant(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	rp, err := s.relyingParty(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	data, err := s.ceremonies.take(req.Ceremony, ceremonyRegister, u.ID, rp.Config.RPID, time.Now())
	if err != nil {
		writeErr(w, err)
		return
	}
	pu, err := s.passkeysFor(r.Context(), u, rp.Config.RPID)
	if err != nil {
		writeErr(w, err)
		return
	}
	cred, err := finishPasskeyRegistration(rp, pu, data, req.Credential)
	if err == nil {
		err = s.savePasskey(r.Context(), u, rp.Config.RPID, req.Name, cred)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	if pending != nil {
		if err := s.markEnrolled(r.Context(), *pending); err != nil {
			writeErr(w, err)
			return
		}
		s.auditAs(r, u, "", "account.2fa_enrolled", u.Email, http.StatusCreated, map[string]any{"factor": "passkey"})
		writeJSON(w, http.StatusOK, map[string]string{"codes": "/login/enroll/codes"})
		return
	}
	auditNote(r.Context(), "factor", "passkey")
	writeJSON(w, http.StatusOK, map[string]string{"redirect": "/account?" + url.Values{"flash": {"Passkey added."}}.Encode() + "#2fa"})
}

// --- the account page

// needRecentPage checks that the request signed in recently (needRecent); if not, it
// sends the browser to confirm it's them first, coming back to the account page, and
// reports false.
func (s *server) needRecentPage(w http.ResponseWriter, r *http.Request) bool {
	p, _ := principalFrom(r.Context())
	if needRecent(p, time.Now()) == nil {
		return true
	}
	http.Redirect(w, r, "/account/confirm?"+url.Values{"next": {"/account#2fa"}}.Encode(), http.StatusSeeOther)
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
		codes, err = s.confirmTOTP(r.Context(), p.User, id, r.FormValue("code"))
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

// The two-factor pages' templates, parsed at start, and the passkey script.
var (
	secondFactorPage = page(dashboardFile("templates/second_factor.html"))
	enrollPage       = page(dashboardFile("templates/enroll.html"))
	confirmPage      = page(dashboardFile("templates/confirm.html"))
	// passkeyJS makes and uses passkeys for the pages that offer them. Served at
	// /assets/passkey.js.
	passkeyJS = dashboardFile("static/passkey.js")
)
