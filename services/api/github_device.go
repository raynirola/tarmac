// Signing in from the CLI with GitHub's device flow. The CLI gets a handle and the code
// to type at GitHub; the device code itself never leaves the server. The calls to
// GitHub are in github_app_oauth.go.

package main

import (
	"errors"
	"net/http"
	"strings"
	"time"
)

// deviceSession is a device sign-in in progress, kept in server.oauthStates under the
// handle the CLI polls with.
type deviceSession struct {
	code    deviceCode
	expires time.Time
	next    time.Time // GitHub's minimum polling interval
}

// handleStartDevice starts a device sign-in. The CLI gets a handle and the code to type
// at GitHub; the device code itself never leaves the server.
func (s *server) handleStartDevice(w http.ResponseWriter, r *http.Request) {
	if s.github == nil {
		writeErr(w, notFoundf("GitHub isn't configured on this platform"))
		return
	}
	dc, err := s.github.startDevice(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	handle, _ := newSecret("tmd_")
	interval := time.Duration(max(dc.Interval, 5)) * time.Second
	s.oauthStates.Store(handle, deviceSession{code: dc, expires: time.Now().Add(time.Duration(dc.ExpiresIn) * time.Second), next: time.Now().Add(interval)})
	writeJSON(w, http.StatusCreated, map[string]any{"handle": handle, "user_code": dc.UserCode, "verification_uri": dc.VerificationURI,
		"expires_in": dc.ExpiresIn, "interval": int(interval.Seconds())})
}

// handlePollDevice takes {"handle", "token_name"?}: 202 while waiting, then the same
// response as a password login.
func (s *server) handlePollDevice(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Handle    string `json:"handle"`
		TokenName string `json:"token_name"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	v, ok := s.oauthStates.Load(req.Handle)
	ds, isDevice := v.(deviceSession)
	if !ok || !isDevice || !strings.HasPrefix(req.Handle, "tmd_") || time.Now().After(ds.expires) {
		s.oauthStates.Delete(req.Handle)
		writeErr(w, badRequestf("that sign-in expired; run tarmac login --github again"))
		return
	}
	if time.Now().Before(ds.next) {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
		return
	}
	ds.next = time.Now().Add(time.Duration(max(ds.code.Interval, 5)) * time.Second)
	s.oauthStates.Store(req.Handle, ds)
	token, err := s.github.pollDevice(r.Context(), ds.code.DeviceCode)
	if errors.Is(err, errDevicePending) {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
		return
	}
	if err != nil {
		s.oauthStates.Delete(req.Handle)
		writeErr(w, err)
		return
	}
	s.oauthStates.Delete(req.Handle)
	gu, err := s.github.user(r.Context(), token)
	if err != nil {
		writeErr(w, err)
		return
	}
	u, err := s.githubSignIn(r.Context(), gu, nil)
	if err != nil {
		s.auditAs(r, User{Email: gu.Email}, "", "account.login", "github:"+gu.Login, http.StatusForbidden, map[string]any{"error": err.Error()})
		writeErr(w, err)
		return
	}
	if req.TokenName == "" {
		req.TokenName = "tarmac CLI"
	}
	s.auditAs(r, u, "", "account.login", u.Email, http.StatusOK, map[string]any{"via": "github", "github": gu.Login, "token": req.TokenName})
	s.respondWithToken(w, r, u, req.TokenName, http.StatusOK)
}
