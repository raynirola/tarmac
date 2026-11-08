// The dashboard's passkey ceremonies, JSON calls from web/static/passkey.js: signing
// in with a passkey from the sign-in page (both factors at once), and making one while
// enrolling a first factor or from the account page. The WebAuthn side is in
// passkeys.go.

package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"time"
)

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
	id, err := s.putCeremony(r.Context(), ceremony{purpose: ceremonyLogin, rpID: rp.Config.RPID, data: *data}, clientIP(r))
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
	data, err := s.takeCeremony(r.Context(), req.Ceremony, ceremonyLogin, "", rp.Config.RPID)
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
	rememberSignIn(w, r, viaPasskey)
	s.auditAs(r, pu.user, "", "account.login", pu.user.Email, http.StatusOK, map[string]any{"via": viaPasskey})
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
	id, err := s.putCeremony(r.Context(), ceremony{purpose: ceremonyRegister, userID: u.ID, rpID: rp.Config.RPID, data: *data}, clientIP(r))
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
	data, err := s.takeCeremony(r.Context(), req.Ceremony, ceremonyRegister, u.ID, rp.Config.RPID)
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
		err = s.savePasskey(r.Context(), u, rp.Config.RPID, req.Name, cred, pending)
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
