// Signing the CLI in from the browser: `tarmac login --browser` asks for a request
// (POST /v1/auth/cli), prints the dashboard's approval page and a short code, and polls.
// Someone fully signed in to the dashboard (both factors, or a passkey) enters the code
// there and approves; the CLI's next poll gets an API token for them, once. It's how
// accounts with only passkeys sign the CLI in, and an alternative for anyone.
//
// Requests live in memory for cliApprovalLifetime and are used once. Starting them is
// limited per client address (throttledRoutes) and in total (maxCLIApprovals);
// entering codes is limited per account (authLimits). The poll handle is a long random
// secret only the CLI has; the short code only matters together with a signed-in
// browser.

package main

import (
	"crypto/rand"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Browser approval settings: how long a request lasts, how often the CLI may poll, and
// the most requests open at once.
const (
	cliApprovalLifetime = 10 * time.Minute
	cliPollInterval     = 3 * time.Second
	maxCLIApprovals     = 1000
)

// cliCodeAlphabet is what approval codes are written in: consonants only, so a code
// never spells a word and no two letters look alike.
const cliCodeAlphabet = "BCDFGHJKLMNPQRSTVWXZ"

// Answers about approval requests, as people see them.
var (
	errApprovalGone  = &apiError{http.StatusNotFound, "that sign-in request expired or was used; run tarmac login --browser again"}
	errApprovalCode  = &apiError{http.StatusNotFound, "no sign-in request has that code; check it, or start again in your terminal"}
	errApprovalsFull = &apiError{http.StatusServiceUnavailable, "we're busy right now; try again in a moment"}
)

// cliApproval is one request: its code, when it expires, when the CLI may next poll,
// and the account that approved it, once one has.
type cliApproval struct {
	code     string
	expires  time.Time
	nextPoll time.Time
	approved *User
}

// cliApprovals holds the open requests by poll handle, and their handles by code. It's
// safe for concurrent use; the zero value is empty and ready.
type cliApprovals struct {
	mu       sync.Mutex
	byHandle map[string]*cliApproval
	byCode   map[string]string
}

// newCLICode is an approval code: eight consonants, written XXXX-XXXX.
func newCLICode() string {
	b := make([]byte, 8)
	rand.Read(b)
	for i := range b {
		b[i] = cliCodeAlphabet[int(b[i])%len(cliCodeAlphabet)]
	}
	return string(b[:4]) + "-" + string(b[4:])
}

// normalizeCLICode is a code as someone typed it: uppercased, without spaces or dashes,
// with the dash put back.
func normalizeCLICode(code string) string {
	c := strings.ToUpper(normalizeCode(code))
	if len(c) != 8 {
		return c
	}
	return c[:4] + "-" + c[4:]
}

// sweep forgets expired requests. The caller holds the lock.
func (a *cliApprovals) sweep(now time.Time) {
	for h, req := range a.byHandle {
		if now.After(req.expires) {
			delete(a.byCode, req.code)
			delete(a.byHandle, h)
		}
	}
}

// start opens a request at now, returning the CLI's poll handle and the code to show.
func (a *cliApprovals) start(now time.Time) (handle, code string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.byHandle == nil {
		a.byHandle, a.byCode = map[string]*cliApproval{}, map[string]string{}
	}
	a.sweep(now)
	if len(a.byHandle) >= maxCLIApprovals {
		return "", "", errApprovalsFull
	}
	for code == "" || a.byCode[code] != "" {
		code = newCLICode()
	}
	handle, _ = newSecret("tmb_")
	a.byHandle[handle] = &cliApproval{code: code, expires: now.Add(cliApprovalLifetime)}
	a.byCode[code] = handle
	return handle, code, nil
}

// approve approves the open, unapproved request with code for account u, at now.
func (a *cliApprovals) approve(code string, u User, now time.Time) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	req := a.byHandle[a.byCode[normalizeCLICode(code)]]
	if req == nil || now.After(req.expires) || req.approved != nil {
		return errApprovalCode
	}
	req.approved = &u
	return nil
}

// poll answers the CLI polling with handle at now: the approving account once (the
// request is gone after), or nil while it waits. Polling sooner than cliPollInterval
// after the last poll waits too; an unknown or expired handle is errApprovalGone.
func (a *cliApprovals) poll(handle string, now time.Time) (*User, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	req := a.byHandle[handle]
	if req == nil || now.After(req.expires) {
		return nil, errApprovalGone
	}
	if req.approved == nil || now.Before(req.nextPoll) {
		req.nextPoll = now.Add(cliPollInterval)
		return nil, nil
	}
	delete(a.byCode, req.code)
	delete(a.byHandle, handle)
	return req.approved, nil
}

// handleStartCLIApproval opens a browser approval request for the CLI.
func (s *server) handleStartCLIApproval(w http.ResponseWriter, r *http.Request) {
	handle, code, err := s.cliApprovals.start(time.Now())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"handle": handle, "user_code": code,
		"verification_uri": s.dashboardURL + "/cli/approve", "expires_in": int(cliApprovalLifetime.Seconds()),
		"interval": int(cliPollInterval.Seconds())})
}

// cliPollRequest polls a browser approval request: its handle, and what to name the
// token it gets.
type cliPollRequest struct {
	Handle    string `json:"handle"`
	TokenName string `json:"token_name,omitempty"`
}

// handlePollCLIApproval takes a cliPollRequest: 202 while it waits, then the same
// response as a sign-in, with a token for the account that approved it.
func (s *server) handlePollCLIApproval(w http.ResponseWriter, r *http.Request) {
	var req cliPollRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	u, err := s.cliApprovals.poll(req.Handle, time.Now())
	if err != nil {
		writeErr(w, err)
		return
	}
	if u == nil {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
		return
	}
	if req.TokenName == "" {
		req.TokenName = "tarmac CLI"
	}
	s.auditAs(r, *u, "", "account.login", u.Email, http.StatusOK, map[string]any{"via": "browser approval", "token": req.TokenName})
	s.respondWithToken(w, r, *u, req.TokenName, tokenAsk{}, http.StatusOK)
}

// pageCLIApproval shows the form for approving a CLI sign-in with its code.
func (s *server) pageCLIApproval(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	render(w, cliApprovePage, map[string]any{"Title": "Sign in the CLI", "Email": p.User.Email, "Code": r.URL.Query().Get("code")})
}

// actionCLIApproval approves the CLI sign-in with the form's code for the signed-in
// account. Codes entered are limited per account.
func (s *server) actionCLIApproval(w http.ResponseWriter, r *http.Request) {
	p, _ := principalFrom(r.Context())
	code := r.FormValue("code")
	err := s.authLimits.account(p.User.ID)
	if err == nil {
		err = s.cliApprovals.approve(code, p.User, time.Now())
	}
	if err != nil {
		w.WriteHeader(errStatus(err))
		render(w, cliApprovePage, map[string]any{"Title": "Sign in the CLI", "Email": p.User.Email, "Code": code, "Err": userMessage(err)})
		return
	}
	auditNote(r.Context(), "account", p.User.Email)
	render(w, cliApprovePage, map[string]any{"Title": "Sign in the CLI", "Approved": true})
}

// cliApprovePage is the CLI approval page's template.
var cliApprovePage = page(dashboardFile("templates/cli_approve.html"))
