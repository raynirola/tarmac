// The dashboard's two-factor pages that a pending sign-in reaches (pending_signin.go):
// the second-factor page, and enrollment, which first asks an account with no factor
// yet for the code emailed to its address (or to confirm its address) before it
// chooses one. Passkey ceremonies are in dashboard_passkeys.go, the account page's
// two-factor section in dashboard_2fa_account.go.

package main

import (
	"io"
	"net/http"

	"github.com/jackc/pgx/v5"
)

// dashboard2FARoutes registers the second-factor, enrollment, passkey and account
// two-factor pages and forms, the CLI approval page, and serves /assets/passkey.js.
func (s *server) dashboard2FARoutes(rt *router) {
	rt.HandleFunc("GET /assets/passkey.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		io.WriteString(w, passkeyJS)
	})
	rt.HandleFunc("GET /login/2fa", s.pageSecondFactor)
	rt.HandleFunc("POST /login/2fa", s.actionSecondFactor)
	rt.HandleFunc("POST /login/passkey/options", s.actionPasskeyLoginOptions)
	rt.HandleFunc("POST /login/passkey", s.actionPasskeyLogin)
	rt.HandleFunc("GET /login/enroll", s.pageEnroll)
	rt.HandleFunc("POST /login/enroll/email", s.actionEnrollEmail)
	rt.HandleFunc("POST /login/enroll/resend", s.actionEnrollResend)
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
	clearCookie(w, r, pendingCookie)
	if err := s.startSession(w, r, p.User); err != nil {
		pageErr(w, err)
		return
	}
	rememberSignIn(w, r, p.FirstFactor)
	s.auditAs(r, p.User, "", "account.login", p.User.Email, http.StatusOK,
		map[string]any{"via": p.FirstFactor, "second_factor": method, "failed_codes": p.Failures})
	http.Redirect(w, r, safeNext(p.Next), http.StatusSeeOther)
}

// --- enrollment

// pageEnroll offers an account with no factor yet its choice of first one, an
// authenticator app or a passkey, once it proved its address in this sign-in; until
// then, it asks for the code emailed to it, or to confirm its address.
func (s *server) pageEnroll(w http.ResponseWriter, r *http.Request) {
	p, err := s.factorlessPending(r)
	if err != nil {
		s.enrollRefused(w, r, err)
		return
	}
	s.renderEnroll(w, r, p, nil)
}

// factorlessPending is the request's pending sign-in, if its account has no factor yet
// (errAlreadyEnabled otherwise).
func (s *server) factorlessPending(r *http.Request) (pendingSignIn, error) {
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

// enrollingPending is the request's pending sign-in, if its account has no factor yet
// and it proved the account's address (mayProveEmail): only such a one may enroll on
// the way in.
func (s *server) enrollingPending(r *http.Request) (pendingSignIn, error) {
	p, err := s.factorlessPending(r)
	if err == nil {
		err = mayProveEmail(p)
	}
	return p, err
}

// enrollRefused answers an enrollment step that isn't for this sign-in: one whose
// account has a factor now goes to the second-factor page (which finishes a sign-in
// that just enrolled it), and one that hasn't proved its address yet to the page that
// asks it to.
func (s *server) enrollRefused(w http.ResponseWriter, r *http.Request, err error) {
	switch err {
	case errAlreadyEnabled:
		http.Redirect(w, r, "/login/2fa", http.StatusSeeOther)
	case errProveEmailFirst, errConfirmEmailFirst:
		http.Redirect(w, r, "/login/enroll", http.StatusSeeOther)
	default:
		pageErr(w, err)
	}
}

// renderEnroll draws the enrollment page for p, with data on top (an authenticator
// app being set up, an error, a message): the choice of factor, or, until p proved its
// account's address, the form for the emailed code (NeedCode) or the request to
// confirm the address (Unconfirmed).
func (s *server) renderEnroll(w http.ResponseWriter, r *http.Request, p pendingSignIn, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	_, _, passkeysHere := webauthnRP(s.dashboardURL, r)
	data["Title"], data["Email"], data["PasskeysHere"] = "Set up two-factor authentication", p.User.Email, passkeysHere
	if !p.EmailProved {
		data["NeedCode"], data["Unconfirmed"] = p.User.EmailVerified, !p.User.EmailVerified
	}
	render(w, enrollPage, data)
}

// actionEnrollEmail checks the code emailed to an account with no factor yet; a right
// one goes on to choosing its first factor. Wrong codes count against the code and the
// account (tryEmailCode).
func (s *server) actionEnrollEmail(w http.ResponseWriter, r *http.Request) {
	p, err := s.factorlessPending(r)
	if err != nil {
		s.enrollRefused(w, r, err)
		return
	}
	if err := s.tryEmailCode(r, p, r.FormValue("code")); err != nil {
		w.WriteHeader(errStatus(err))
		s.renderEnroll(w, r, p, map[string]any{"Err": userMessage(err)})
		return
	}
	http.Redirect(w, r, "/login/enroll", http.StatusSeeOther)
}

// actionEnrollResend emails an account with no factor yet another code, or another
// confirmation link if its address isn't confirmed (sendEnrollEmail).
func (s *server) actionEnrollResend(w http.ResponseWriter, r *http.Request) {
	p, err := s.factorlessPending(r)
	if err != nil {
		s.enrollRefused(w, r, err)
		return
	}
	data := map[string]any{"Sent": "Sent. Check your inbox."}
	if err := s.sendEnrollEmail(r, p); err != nil {
		w.WriteHeader(errStatus(err))
		data = map[string]any{"Err": userMessage(err)}
	}
	s.renderEnroll(w, r, p, data)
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
		codes, err = s.confirmTOTP(r.Context(), p.User, id, r.FormValue("code"), &p)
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

// The two-factor pages' templates, parsed at start, and the passkey script.
var (
	secondFactorPage = page(dashboardFile("templates/second_factor.html"))
	enrollPage       = page(dashboardFile("templates/enroll.html"))
	confirmPage      = page(dashboardFile("templates/confirm.html"))
	// passkeyJS makes and uses passkeys for the pages that offer them. Served at
	// /assets/passkey.js.
	passkeyJS = dashboardFile("static/passkey.js")
)
