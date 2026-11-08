// Signing in through the API and CLI with a second factor. A right password (or GitHub's
// device flow) answers with a challenge, not a token: POST /v1/auth/login/second-factor
// with the challenge and an authenticator or recovery code gets the token. An account
// with no factor yet is refused with enrollment_required, carrying a challenge it can
// enroll an authenticator app with here, or it signs in at the dashboard. First it
// proves it has its address (email_codes.go): a confirmed one was just emailed a code
// (email_code_sent), to give POST /v1/auth/login/enroll/email; an unconfirmed one
// (email_unconfirmed) confirms it with its link and the challenge (POST /v1/auth/verify).
// POST .../enroll/email/send sends another code, or confirmation link. Then POST
// /v1/auth/login/enroll, and .../confirm with a code from the app, answers with the
// token and the account's recovery codes. Accounts with only passkeys sign the CLI in
// from the browser (cli_approval.go).

package main

import (
	"net/http"
	"time"
)

// signInChallenge is what a sign-in that passed its first factor answers: the
// challenge, when it expires and the methods that can finish it (factors.methods). For
// an account with no factor yet, EnrollmentRequired is set and EnrollURL is where to
// do it in the browser, and EmailCodeSent says a code to prove the address with went
// to it, or EmailUnconfirmed that it has to be confirmed first; on a sign-in it's an
// error, with its message.
type signInChallenge struct {
	Error              string    `json:"error,omitempty"`
	Challenge          string    `json:"challenge"`
	ExpiresAt          time.Time `json:"expires_at"`
	Methods            []string  `json:"methods,omitempty"`
	EnrollmentRequired bool      `json:"enrollment_required,omitempty"`
	EnrollURL          string    `json:"enroll_url,omitempty"`
	EmailCodeSent      bool      `json:"email_code_sent,omitempty"`
	EmailUnconfirmed   bool      `json:"email_unconfirmed,omitempty"`
}

// Answers about second factors in the API, as people see them.
var (
	errTooManyCodes   = &apiError{http.StatusTooManyRequests, "too many wrong codes; sign in again"}
	errAlreadyEnabled = conflictf("two-factor authentication is already set up for this account; sign in with it")
	errEnrollFirst    = &apiError{http.StatusForbidden, "set up two-factor authentication first"}
)

// respondWithChallenge starts a pending API sign-in for u, after first factor first,
// and answers with its challenge under status. An account with no factor yet gets
// enrollment_required (on a sign-in, status 200, that's a 403 error), and a code to
// prove its address with is emailed to it if it's confirmed (within the limits).
func (s *server) respondWithChallenge(w http.ResponseWriter, r *http.Request, u User, first string, status int) {
	f, err := s.factorsOf(r.Context(), u.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	p, token, expires, err := s.newChallenge(r.Context(), u, first)
	if err != nil {
		writeErr(w, err)
		return
	}
	c := signInChallenge{Challenge: token, ExpiresAt: expires, Methods: f.methods()}
	if f.count() == 0 {
		if c, err = s.enrollmentChallenge(r, p, c); err != nil {
			writeErr(w, err)
			return
		}
		if status == http.StatusOK {
			status = http.StatusForbidden
			c.Error = "set up two-factor authentication first: sign in at " + c.EnrollURL + ", or with tarmac login"
		}
	}
	writeJSON(w, status, c)
}

// enrollmentChallenge fills in c, the challenge of pending sign-in p whose account has
// no factor yet: where to enroll in the browser, and how its address is to be proved,
// emailing it a code if it's confirmed. A code over the mailbox's limit isn't sent, and
// isn't an error: the client asks for one again later.
func (s *server) enrollmentChallenge(r *http.Request, p pendingSignIn, c signInChallenge) (signInChallenge, error) {
	c.EnrollmentRequired, c.EnrollURL = true, s.dashboardURL+"/login"
	if !p.User.EmailVerified {
		c.EmailUnconfirmed = true
		return c, nil
	}
	err := s.sendEmailCode(r.Context(), p)
	c.EmailCodeSent = err == nil
	if err == errEmailCodeThrottled {
		err = nil
	}
	return c, err
}

// secondFactorRequest finishes a pending API sign-in: its challenge, a code (an
// authenticator's, or a recovery code) and what to name the token.
type secondFactorRequest struct {
	Challenge string `json:"challenge"`
	Code      string `json:"code"`
	TokenName string `json:"token_name,omitempty"`
}

// handleSecondFactor takes a secondFactorRequest and answers with an API token, as a
// sign-in does. A wrong code counts against the challenge, the account and the client.
func (s *server) handleSecondFactor(w http.ResponseWriter, r *http.Request) {
	var req secondFactorRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	p, err := s.pendingChallenge(r.Context(), req.Challenge)
	if err != nil {
		writeErr(w, err)
		return
	}
	f, err := s.factorsOf(r.Context(), p.User.ID)
	if err == nil {
		err = s.answerableHere(f, req.Code)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	method, err := s.checkSecondFactor(r, p.User, req.Code)
	if err == errBadCode {
		err = s.secondFactorFailed(r, p, method)
	}
	if err == nil {
		err = s.takePending(r.Context(), p)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	name := tokenName(req.TokenName)
	s.auditAs(r, p.User, "", "account.login", p.User.Email, http.StatusOK, map[string]any{"via": p.FirstFactor, "second_factor": method,
		"failed_codes": p.Failures, "token": name})
	s.respondWithToken(w, r, p.User, name, tokenAsk{SignIn: true}, http.StatusOK)
}

// answerableHere checks that a pending API sign-in of an account with factors f can be
// finished with code here: an account with none enrolls first (errEnrollFirst), and an
// authenticator code for one with only passkeys is pointed to the browser.
func (s *server) answerableHere(f factors, code string) error {
	switch {
	case f.count() == 0:
		return errEnrollFirst
	case len(f.TOTP) == 0 && isTOTPCode(code):
		return &apiError{http.StatusBadRequest, "this account signs in with a passkey: run tarmac login --browser, or sign in at " +
			s.dashboardURL + " (a recovery code works here too)"}
	}
	return nil
}

// tokenName is the name a sign-in's token gets: the one asked for, or "tarmac CLI".
func tokenName(asked string) string {
	if asked == "" {
		return "tarmac CLI"
	}
	return asked
}

// secondFactorFailed counts a wrong code (of method, totp or recovery) against pending
// sign-in p, auditing failures in summary (auditFailureNow), and returns the answer:
// errBadCode, or errTooManyCodes once that used the sign-in up.
func (s *server) secondFactorFailed(r *http.Request, p pendingSignIn, method string) error {
	failures, exhausted, err := s.failedSecondFactor(r.Context(), p)
	if err != nil {
		return err
	}
	if auditFailureNow(failures) || exhausted {
		s.auditAs(r, p.User, "", "account.second_factor_failed", p.User.Email, http.StatusUnauthorized,
			map[string]any{"failures": failures, "method": method, "ended": exhausted})
	}
	if exhausted {
		return errTooManyCodes
	}
	return errBadCode
}

// factorlessChallenge is the pending API sign-in a challenge stands for, if its account
// has no factor yet (otherwise errAlreadyEnabled).
func (s *server) factorlessChallenge(r *http.Request, challenge string) (pendingSignIn, error) {
	p, err := s.pendingChallenge(r.Context(), challenge)
	if err != nil {
		return p, err
	}
	has, err := s.hasFactor(r.Context(), p.User.ID)
	if err == nil && has {
		err = errAlreadyEnabled
	}
	return p, err
}

// enrollingChallenge is the pending API sign-in a challenge stands for, if its account
// has no factor yet and it proved the account's address (mayProveEmail): the only one
// that may enroll here.
func (s *server) enrollingChallenge(r *http.Request, challenge string) (pendingSignIn, error) {
	p, err := s.factorlessChallenge(r, challenge)
	if err == nil {
		err = mayProveEmail(p)
	}
	return p, err
}

// emailCodeRequest proves a pending API sign-in's address: its challenge, and the code
// emailed for it.
type emailCodeRequest struct {
	Challenge string `json:"challenge"`
	Code      string `json:"code"`
}

// handleEnrollEmail takes an emailCodeRequest from an account with no factor yet: a
// right code lets its challenge enroll one. Wrong codes count against the code and the
// account (tryEmailCode).
func (s *server) handleEnrollEmail(w http.ResponseWriter, r *http.Request) {
	var req emailCodeRequest
	err := decodeJSON(r, &req)
	var p pendingSignIn
	if err == nil {
		p, err = s.factorlessChallenge(r, req.Challenge)
	}
	if err == nil {
		err = s.tryEmailCode(r, p, req.Code)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "that's your address; set up an authenticator app next"})
}

// handleSendEnrollEmail takes {"challenge"} from an account with no factor yet and
// emails it another code to prove its address with, or, if it isn't confirmed yet,
// another confirmation link, within the limits on either.
func (s *server) handleSendEnrollEmail(w http.ResponseWriter, r *http.Request) {
	var req struct{ Challenge string }
	err := decodeJSON(r, &req)
	var p pendingSignIn
	if err == nil {
		p, err = s.factorlessChallenge(r, req.Challenge)
	}
	if err == nil {
		err = s.sendEnrollEmail(r, p)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "sent; check your inbox"})
}

// sendEnrollEmail emails pending sign-in p, whose account has no factor yet, what it
// needs to prove its address: a new code, or a confirmation link if it isn't confirmed
// yet. One that proved it already gets nothing.
func (s *server) sendEnrollEmail(r *http.Request, p pendingSignIn) error {
	switch {
	case p.EmailProved:
		return nil
	case !p.User.EmailVerified:
		return s.resendVerification(r, p.User)
	}
	return s.sendEmailCode(r.Context(), p)
}

// totpSetup is a new authenticator app to set up: its ID, its secret (base32) and the
// otpauth:// URI apps read (as a QR code, or pasted).
type totpSetup struct {
	Device string `json:"device"`
	Secret string `json:"secret"`
	URI    string `json:"uri"`
}

// handleEnrollTOTP takes {"challenge", "name"?} from an account with no factor yet and
// starts setting up an authenticator app for it.
func (s *server) handleEnrollTOTP(w http.ResponseWriter, r *http.Request) {
	var req struct{ Challenge, Name string }
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	p, err := s.enrollingChallenge(r, req.Challenge)
	if err == nil {
		err = s.authLimits.account(p.User.ID)
	}
	var id string
	var secret []byte
	if err == nil {
		id, secret, err = s.startTOTP(r.Context(), p.User, req.Name)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, totpSetup{Device: id, Secret: totpEncoding.EncodeToString(secret), URI: totpURI(secret, p.User.Email)})
}

// confirmEnrollRequest confirms an authenticator app set up with handleEnrollTOTP: the
// challenge, the device, a code from it and what to name the token.
type confirmEnrollRequest struct {
	Challenge string `json:"challenge"`
	Device    string `json:"device"`
	Code      string `json:"code"`
	TokenName string `json:"token_name,omitempty"`
}

// handleConfirmEnrollTOTP takes a confirmEnrollRequest and, with a right code, finishes
// the sign-in: it answers with an API token, as a sign-in does, and the account's
// recovery codes, shown this once.
func (s *server) handleConfirmEnrollTOTP(w http.ResponseWriter, r *http.Request) {
	var req confirmEnrollRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	p, err := s.enrollingChallenge(r, req.Challenge)
	if err == nil {
		err = s.authLimits.secondFactor(p.User.ID, clientIP(r))
	}
	var codes []string
	if err == nil {
		codes, err = s.confirmTOTP(r.Context(), p.User, req.Device, req.Code, &p)
	}
	if err == errBadCode {
		err = s.secondFactorFailed(r, p, "totp")
	}
	if err == nil {
		err = s.takePending(r.Context(), p)
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	s.auditAs(r, p.User, "", "account.2fa_enrolled", p.User.Email, http.StatusCreated, map[string]any{"factor": "totp"})
	name := tokenName(req.TokenName)
	s.auditAs(r, p.User, "", "account.login", p.User.Email, http.StatusOK, map[string]any{"via": p.FirstFactor, "second_factor": "totp", "token": name})
	resp, err := s.tokenResponse(r, p.User, name, tokenAsk{SignIn: true})
	if err != nil {
		writeErr(w, err)
		return
	}
	resp["recovery_codes"] = codes
	writeJSON(w, http.StatusOK, resp)
}
