// Signing in through the API and CLI with a second factor. A right password (or GitHub's
// device flow) answers with a challenge, not a token: POST /v1/auth/login/second-factor
// with the challenge and an authenticator or recovery code gets the token. An account
// with no factor yet is refused with enrollment_required, carrying a challenge it can
// enroll an authenticator app with here (POST /v1/auth/login/enroll, then .../confirm,
// which answers with the token and the account's recovery codes) or it signs in at the
// dashboard. Accounts with only passkeys sign the CLI in from the browser
// (cli_approval.go).

package main

import (
	"net/http"
	"time"
)

// signInChallenge is what a sign-in that passed its first factor answers: the
// challenge, when it expires and the methods that can finish it (factors.methods). For
// an account with no factor yet, EnrollmentRequired is set and EnrollURL is where to
// do it in the browser; on a sign-in it's an error, with its message.
type signInChallenge struct {
	Error              string    `json:"error,omitempty"`
	Challenge          string    `json:"challenge"`
	ExpiresAt          time.Time `json:"expires_at"`
	Methods            []string  `json:"methods,omitempty"`
	EnrollmentRequired bool      `json:"enrollment_required,omitempty"`
	EnrollURL          string    `json:"enroll_url,omitempty"`
}

// Answers about second factors in the API, as people see them.
var (
	errTooManyCodes   = &apiError{http.StatusTooManyRequests, "too many wrong codes; sign in again"}
	errAlreadyEnabled = conflictf("two-factor authentication is already set up for this account; sign in with it")
	errEnrollFirst    = &apiError{http.StatusForbidden, "set up two-factor authentication first"}
)

// respondWithChallenge starts a pending API sign-in for u, after first factor first,
// and answers with its challenge under status. An account with no factor yet gets
// enrollment_required: on a sign-in (status 200) that's a 403 error.
func (s *server) respondWithChallenge(w http.ResponseWriter, r *http.Request, u User, first string, status int) {
	f, err := s.factorsOf(r.Context(), u.ID)
	if err != nil {
		writeErr(w, err)
		return
	}
	token, expires, err := s.newChallenge(r.Context(), u, first)
	if err != nil {
		writeErr(w, err)
		return
	}
	c := signInChallenge{Challenge: token, ExpiresAt: expires, Methods: f.methods()}
	if f.count() == 0 {
		c.EnrollmentRequired, c.EnrollURL = true, s.dashboardURL+"/login"
		if status == http.StatusOK {
			status = http.StatusForbidden
			c.Error = "set up two-factor authentication first: sign in at " + c.EnrollURL + ", or with tarmac login"
		}
	}
	writeJSON(w, status, c)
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
	has, err := s.hasFactor(r.Context(), p.User.ID)
	if err == nil && !has {
		err = errEnrollFirst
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

// enrollingChallenge is the pending API sign-in a challenge stands for, if its account
// has no factor yet (otherwise errAlreadyEnabled): the only one that may enroll here.
func (s *server) enrollingChallenge(r *http.Request, challenge string) (pendingSignIn, error) {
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
		codes, err = s.confirmTOTP(r.Context(), p.User, req.Device, req.Code)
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
