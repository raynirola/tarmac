// The authentication middleware: which routes are public or workspace-less, protect,
// which signs requests in, picks their workspace and checks the role they need, and
// rate limiting of failed sign-ins.

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// publicRoutes are the routes anyone may call, signed in or not.
var publicRoutes = map[string]bool{
	"GET /healthz": true, "POST /v1/auth/signup": true, "POST /v1/auth/login": true,
	"POST /v1/auth/password/forgot": true, "POST /v1/auth/password/reset": true,
	"GET /login": true, "POST /login": true, "GET /signup": true, "POST /signup": true, "GET /invite/{token}": true,
	"GET /forgot": true, "POST /forgot": true, "GET /reset/{token}": true, "POST /reset/{token}": true,
	"POST /webhooks/github": true, "GET /login/github": true, "GET /github/callback": true,
	"POST /v1/auth/github/device": true, "GET /v1/openapi.json": true, "POST /v1/auth/github/device/poll": true, "GET /assets/live.js": true,
	"POST /v1/auth/verify": true, "GET /verify/{token}": true, "POST /verify/{token}": true,
	// Finishing a sign-in with its second factor (api_2fa.go, cli_approval.go, passkeys.go).
	"POST /v1/auth/login/second-factor": true, "POST /v1/auth/login/enroll": true, "POST /v1/auth/login/enroll/confirm": true,
	"POST /v1/auth/login/enroll/email": true, "POST /v1/auth/login/enroll/email/send": true,
	"POST /v1/auth/cli": true, "POST /v1/auth/cli/poll": true,
	"POST /login/passkey/options": true, "POST /login/passkey": true, "GET /assets/passkey.js": true,
}

// userRoutes are the routes for a signed-in user that don't act in a workspace.
var userRoutes = map[string]bool{
	"GET /v1/me": true, "PATCH /v1/me": true, "POST /v1/me/password": true, "POST /v1/auth/logout": true, "GET /v1/workspaces": true, "POST /v1/workspaces": true,
	"POST /v1/invitations/accept": true, "GET /v1/tokens": true, "POST /v1/tokens": true, "DELETE /v1/tokens/{id}": true,
	"POST /invite/{token}": true, "POST /logout": true, "GET /workspaces/new": true, "POST /workspaces/new": true,
	"POST /workspace/switch": true, "POST /account/profile": true, "POST /account/password": true,
	"POST /account/tokens": true, "POST /account/tokens/{id}/revoke": true, "POST /account/github/{subject}/remove": true,
	"GET /account/github/confirm": true, "POST /account/github/confirm": true,
	"POST /v1/me/verify": true, "GET /verify": true, "POST /account/verify": true,
	"GET /cli/approve": true, "POST /cli/approve": true, "GET /account/confirm": true, "POST /account/confirm": true,
	// Operators' (needOperator), who needn't belong to a workspace.
	"POST /v1/operator/reset-2fa": true, "GET /v1/suspended-workspaces": true, "POST /v1/suspended-workspaces/{workspace}/restore": true, "DELETE /v1/suspended-workspaces/{workspace}": true,
}

// protect wraps a route's handler with authentication, workspace selection and the
// default role check: viewer to read, developer to change anything. Public routes are
// left as they are. A request without a valid session or token is redirected to the
// sign-in page (dashboard routes) or refused with a 401 (API routes). A sign-in still
// waiting for its second factor only reaches pendingRoutes (pendingGate), and no API
// route.
func (s *server) protect(pattern string, h http.HandlerFunc) http.HandlerFunc {
	return s.protectWith(pattern, s.credentialFor, h)
}

// protectWith is protect, finding each request's credential with find.
func (s *server) protectWith(pattern string, find func(*http.Request) (credential, error), h http.HandlerFunc) http.HandlerFunc {
	if publicRoutes[pattern] {
		return h
	}
	dashboard := !strings.HasPrefix(strings.SplitN(pattern, " ", 2)[1], "/v1/")
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := find(r)
		if err == nil && c.Pending && !dashboard {
			err = errNotFound
		}
		if errors.Is(err, errNotFound) {
			if dashboard {
				http.Redirect(w, r, "/login?next="+r.URL.RequestURI(), http.StatusSeeOther)
			} else {
				writeErr(w, &apiError{http.StatusUnauthorized, "sign in first: tarmac login (or set TARMAC_TOKEN)"})
			}
			return
		}
		if err != nil {
			writeErr(w, err)
			return
		}
		if c.Scope == scopeRead && !readOnlyAllows(r.Method, pattern) {
			writeErr(w, errReadOnlyToken)
			return
		}
		if to, ok := pendingGate(pattern, c); ok && dashboard {
			http.Redirect(w, r, to, http.StatusSeeOther)
			return
		}
		p := principal{User: c.User, Via: c.Via, TokenID: c.TokenID, Session: c.Session, Scope: c.Scope, Expires: c.Expires,
			VerifiedAt: c.VerifiedAt, Pending: c.Pending, PendingHash: c.PendingHash}
		if !userRoutes[pattern] && !c.Pending {
			var ok bool
			if p, ok = s.authorizeWorkspace(w, r, pattern, dashboard, p); !ok {
				return
			}
		}
		h(w, r.WithContext(context.WithValue(r.Context(), principalKey, p)))
	}
}

// authorizeWorkspace sets the workspace p acts in and p's role there, and checks the
// role the request needs: viewer to read, developer to change anything. When it
// refuses, it has written the response (a denied change is audited) and ok is false.
func (s *server) authorizeWorkspace(w http.ResponseWriter, r *http.Request, pattern string, dashboard bool, p principal) (_ principal, ok bool) {
	workspaces, err := s.workspacesFor(r.Context(), p.User.ID)
	if err != nil {
		writeErr(w, err)
		return p, false
	}
	ws, want := chooseWorkspace(r, workspaces)
	if ws.ID != "" {
		p.Workspace, p.Role = ws, p.Scope.capRole(roleNames[ws.Role])
	}
	if p.Workspace.ID == "" {
		if dashboard && len(workspaces) == 0 {
			to := "/workspaces/new"
			if !p.User.EmailVerified { // an invited signup: they confirm, then accept the invitation
				to = "/verify"
			}
			http.Redirect(w, r, to, http.StatusSeeOther)
			return p, false
		}
		writeErr(w, &apiError{http.StatusForbidden, fmt.Sprintf("you're not a member of workspace %q (tarmac workspace list)", want)})
		return p, false
	}
	min := roleDeveloper
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		min = roleViewer
	}
	if p.Role < min {
		if min > roleViewer { // denied changes are audited; denied reads aren't logged
			s.writeAudit(r, p.User, p.Workspace.ID, p.Via, auditAction(pattern), auditTarget(pattern, r), http.StatusForbidden, nil)
		}
		writeErr(w, &apiError{http.StatusForbidden, fmt.Sprintf("this needs the %s role; you're %s in %s", min, p.Role, p.Workspace.Slug)})
		return p, false
	}
	return p, true
}

// chooseWorkspace picks, from the user's workspaces, the one the request asks for:
// by the X-Tarmac-Workspace header, else the dashboard's workspace cookie. With no
// choice, or a stale cookie, it's the first. ws is zero if the request names one the
// user isn't a member of; want is the slug asked for.
func chooseWorkspace(r *http.Request, workspaces []Workspace) (ws Workspace, want string) {
	want = r.Header.Get("X-Tarmac-Workspace")
	fromCookie := false
	if slug, ok := requestCookie(r, workspaceCookie); want == "" && ok {
		want, fromCookie = slug, true
	}
	for _, w := range workspaces {
		if w.Slug == want {
			ws = w
		}
	}
	if ws.ID == "" && (want == "" || fromCookie) && len(workspaces) > 0 {
		ws = workspaces[0]
	}
	return ws, want
}

// loginLimiter limits failed sign-ins: 10 failures per email and client in 10 minutes.
type loginLimiter struct {
	mu    sync.Mutex
	fails map[string][]time.Time
}

// key is what failures are counted by: the client (clientKey) and the email, lowercased. It's
// empty for loopback, which many clients can share (through a tunnel): blocking it would
// let anyone lock anyone out before their password is even checked, so its failures are
// counted per account after the check instead (authLimits.failed).
func (l *loginLimiter) key(r *http.Request, email string) string {
	ip := clientIP(r)
	if sharedAddress(ip) {
		return ""
	}
	return clientKey(ip) + "|" + strings.ToLower(strings.TrimSpace(email))
}

// blocked reports whether key has failed 10 times in the last 10 minutes, forgetting
// older failures.
func (l *loginLimiter) blocked(key string) bool {
	if key == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	recent := l.fails[key][:0]
	for _, t := range l.fails[key] {
		if time.Since(t) < 10*time.Minute {
			recent = append(recent, t)
		}
	}
	if len(recent) == 0 { // forgotten, so many keys don't add up
		delete(l.fails, key)
		return false
	}
	l.fails[key] = recent
	return len(recent) >= 10
}

// fail counts a failed sign-in for key.
func (l *loginLimiter) fail(key string) {
	if key == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fails[key] = append(l.fails[key], time.Now())
}
